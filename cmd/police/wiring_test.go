package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CIC4DA/police/internal/gitlab"
	"github.com/CIC4DA/police/internal/gitlab/gitlabtest"
	"github.com/CIC4DA/police/internal/llm"
	"github.com/CIC4DA/police/internal/llm/openai"
	"github.com/CIC4DA/police/internal/review"
)

// tlsServer starts an HTTPS server for h with httptest's certificate. Its
// handshake errors stay out of the test log: some clients here must refuse it.
func tlsServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// tlsModel starts an HTTPS model server that answers every chat request with
// reply, and counts the requests that got through the handshake.
func tlsModel(t *testing.T, reply string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		var req struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "m" || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("%s for model %q (err %v); want /v1/chat/completions for model m", r.URL.Path, req.Model, err)
		}
		writeReply(w, reply)
	}))
	return srv, &n
}

// writeFile writes data to a file called name in a temporary directory and
// returns its path.
func writeFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// pemFile writes certs to a PEM file and returns its path.
func pemFile(t *testing.T, certs ...*x509.Certificate) string {
	t.Helper()
	var buf bytes.Buffer
	for _, c := range certs {
		if err := pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}); err != nil {
			t.Fatal(err)
		}
	}
	return writeFile(t, "ca.pem", buf.Bytes())
}

// otherCA returns a self-signed CA certificate that signed nothing here, so a
// bundle can hold more than the one certificate that matters.
func otherCA(t *testing.T) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Unrelated Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// certError reports whether err holds a failure to verify a server's
// certificate, whichever platform verifier made it.
func certError(err error) bool {
	_, ok := errors.AsType[*tls.CertificateVerificationError](err)
	return ok
}

// get fetches url with hc and returns the body.
func get(t *testing.T, hc *http.Client, url string) (string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

// caCtx bounds a run that fails on a certificate: the clients retry a failed
// connection, which takes a few seconds, so a hang shows up as a failure.
func caCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestHTTPClientUnset(t *testing.T) {
	for _, tt := range []struct {
		name  string
		unset bool // unset rather than empty
	}{
		{name: "unset", unset: true},
		{name: "empty"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("POLICE_CA_BUNDLE", "")
			if tt.unset {
				os.Unsetenv("POLICE_CA_BUNDLE") // t.Setenv restores it afterwards
			}
			// Nil leaves each client its own default, as before the variable existed.
			if hc, err := httpClient(); hc != nil || err != nil {
				t.Errorf("httpClient() = %v, %v; want nil, nil", hc, err)
			}
		})
	}
}

// TestHTTPClientBundle checks that a client made with POLICE_CA_BUNDLE trusts
// every certificate in it, and leaves the default client as it was.
func TestHTTPClientBundle(t *testing.T) {
	srv := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	tests := []struct {
		name  string
		certs []*x509.Certificate
	}{
		{name: "the server's certificate", certs: []*x509.Certificate{srv.Certificate()}},
		{name: "after another certificate", certs: []*x509.Certificate{otherCA(t), srv.Certificate()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bundle := pemFile(t, tt.certs...)
			t.Setenv("POLICE_CA_BUNDLE", bundle)
			hc, err := httpClient()
			if err != nil || hc == nil {
				t.Fatalf("httpClient() = %v, %v; want a client", hc, err)
			}
			t.Cleanup(hc.CloseIdleConnections)

			if body, err := get(t, hc, srv.URL); err != nil || body != "ok" {
				t.Errorf("GET with the bundle: %q, %v; want ok", body, err)
			}
			// The same request fails without the bundle, so the bundle is what made it work.
			if _, err := get(t, http.DefaultClient, srv.URL); !certError(err) {
				t.Errorf("GET with http.DefaultClient: err = %v, want a certificate error", err)
			}
			// A clone of the default transport keeps HTTPS_PROXY and NO_PROXY working.
			tr, ok := hc.Transport.(*http.Transport)
			if !ok || tr.Proxy == nil {
				t.Fatalf("transport %T, want an *http.Transport that keeps the proxy settings", hc.Transport)
			}

			// The bundle adds to the system's roots, so public hosts still verify.
			want, err := x509.SystemCertPool()
			if err != nil {
				t.Skipf("no system roots to compare with: %v", err)
			}
			data, err := os.ReadFile(bundle)
			if err != nil {
				t.Fatal(err)
			}
			want.AppendCertsFromPEM(data)
			if tr.TLSClientConfig == nil || !tr.TLSClientConfig.RootCAs.Equal(want) {
				t.Error("RootCAs is not the system's roots plus the bundle")
			}
		})
	}
}

// TestHTTPClientBadBundle checks that a bundle that can't be used is a usage
// error naming POLICE_CA_BUNDLE, and that the error never shows the file's contents.
func TestHTTPClientBadBundle(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte(secretToken))
	pasted := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte(secretToken)}))
	tests := []struct {
		name    string
		path    string // the variable's value; "" to write content to a file
		content string
		leak    string // in the file or the value, and must not be in the error
	}{
		// A CI variable of type Variable holds the PEM itself, not a path to it.
		{name: "PEM pasted into the variable", path: pasted, leak: encoded},
		// Some CI settings fold a pasted value onto one line.
		{name: "PEM pasted on one line", path: strings.Join(strings.Fields(pasted), " "), leak: encoded},
		{name: "a value with a newline", path: "token: " + secretToken + "\n/etc/ssl/ca.pem", leak: secretToken},
		{name: "missing file", path: filepath.Join(t.TempDir(), "no-such.pem")},
		{name: "a directory", path: t.TempDir()},
		{name: "empty file"},
		{name: "not PEM", content: "token: " + secretToken + "\n", leak: secretToken},
		{name: "a key but no certificate", leak: encoded,
			content: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte(secretToken)}))},
		{name: "a certificate that doesn't parse", leak: encoded,
			content: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte(secretToken)}))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := tt.path
			if path == "" {
				path = writeFile(t, "ca.pem", []byte(tt.content))
			}
			t.Setenv("POLICE_CA_BUNDLE", path)

			hc, err := httpClient()
			if hc != nil || !errors.Is(err, errUsage) {
				t.Fatalf("httpClient() = %v, %v; want no client and an error wrapping errUsage", hc, err)
			}
			if !strings.Contains(err.Error(), "POLICE_CA_BUNDLE") {
				t.Errorf("err = %v, want it to name POLICE_CA_BUNDLE", err)
			}
			for _, leak := range []string{tt.leak, "-----BEGIN"} {
				if leak != "" && strings.Contains(err.Error(), leak) {
					t.Errorf("err = %v, shows %q from the bundle", err, leak)
				}
			}
		})
	}
}

// TestReviewCABundle checks that police review reaches a model behind a
// private CA once POLICE_CA_BUNDLE holds its certificate, and not without it.
func TestReviewCABundle(t *testing.T) {
	for _, withBundle := range []bool{true, false} {
		t.Run(fmt.Sprintf("bundle %v", withBundle), func(t *testing.T) {
			model, reached := tlsModel(t, finding)
			noModelEnv(t)
			if withBundle {
				t.Setenv("POLICE_CA_BUNDLE", pemFile(t, model.Certificate()))
			}

			stdout, stderr, err := runWithStdin(t, caCtx(t), strings.NewReader(oneFile),
				"review", "--model-url", model.URL+"/v1", "--model", "m")
			if withBundle {
				if err != nil {
					t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
				}
				if stdout != oneFileText {
					t.Errorf("stdout:\n%s\nwant:\n%s", stdout, oneFileText)
				}
				return
			}
			if !certError(err) || errors.Is(err, errUsage) {
				t.Errorf("err = %v, want a certificate error and not a usage error", err)
			}
			if n := reached.Load(); n != 0 {
				t.Errorf("%d requests reached the model, want none", n)
			}
			if stdout != "No findings.\n" {
				t.Errorf("stdout = %q, want the (empty) result written anyway", stdout)
			}
		})
	}
}

// TestReviewMRCABundle checks that with POLICE_CA_BUNDLE, merge request mode
// reaches both a GitLab and a model behind a private CA, and that without it
// the first call to GitLab fails on the certificate, with nothing posted.
func TestReviewMRCABundle(t *testing.T) {
	for _, withBundle := range []bool{true, false} {
		t.Run(fmt.Sprintf("bundle %v", withBundle), func(t *testing.T) {
			s := gitlabtest.New(t)
			s.AddMR("g/p", 1, gitlabtest.MR{
				Title: "Add x", WebURL: "https://gitlab.example/g/p/-/merge_requests/1", TargetBranch: "main",
				Refs: mrRefs, Files: gitlabtest.FilesFromGitDiff(oneFile),
			})
			gl := tlsServer(t, s)
			model, reached := tlsModel(t, finding)
			noModelEnv(t)
			t.Setenv("POLICE_GITLAB_URL", gl.URL)
			t.Setenv("POLICE_GITLAB_TOKEN", gitlabtest.Token)
			t.Setenv("POLICE_MODEL_URL", model.URL+"/v1")
			t.Setenv("POLICE_MODEL", "m")
			if withBundle {
				t.Setenv("POLICE_CA_BUNDLE", pemFile(t, gl.Certificate(), model.Certificate()))
			}

			stdout, stderr, err := runWithStdin(t, caCtx(t), readFails{t}, "review", "--mr", "g/p!1")
			if withBundle {
				if err != nil {
					t.Fatalf("run: %v\nstderr:\n%s", err, stderr)
				}
				if stdout != oneFileText {
					t.Errorf("stdout:\n%s\nwant:\n%s", stdout, oneFileText)
				}
				if inline, _ := postedNotes(s, "g/p", 1); len(inline) != 1 {
					t.Errorf("%d inline comments, want 1", len(inline))
				}
				checkSummary(t, s, "g/p", 1, "1 new comment")
				return
			}
			if !certError(err) || errors.Is(err, errUsage) {
				t.Errorf("err = %v, want a certificate error and not a usage error", err)
			}
			if n := len(s.Requests()); n != 0 {
				t.Errorf("%d requests reached GitLab, want none", n)
			}
			if n := reached.Load(); n != 0 {
				t.Errorf("%d requests reached the model, want none", n)
			}
		})
	}
}

// TestReviewBadCABundle checks that a bad POLICE_CA_BUNDLE stops police review
// in either mode with a usage error naming it, before stdin, the model or
// GitLab is touched.
func TestReviewBadCABundle(t *testing.T) {
	bundles := []struct {
		name string
		path func(t *testing.T) string // the variable's value
		leak string                    // must not be in the error
	}{
		{name: "missing file", path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "no-such.pem") }},
		{name: "no certificates", leak: secretToken, path: func(t *testing.T) string {
			return writeFile(t, "ca.pem", []byte("token: "+secretToken+"\n"))
		}},
		{name: "PEM pasted into the variable", leak: base64.StdEncoding.EncodeToString([]byte(secretToken)),
			path: func(*testing.T) string {
				return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte(secretToken)}))
			}},
	}
	modes := []struct {
		name string
		args []string
	}{
		{name: "diff", args: []string{"review"}},
		{name: "merge request", args: []string{"review", "--mr", "g/p!1"}},
	}
	for _, b := range bundles {
		for _, m := range modes {
			t.Run(b.name+"/"+m.name, func(t *testing.T) {
				s := fakeGitLab(t, "g/p", 1, oneFile)
				gitlabEnv(t, s, unusedModel(t))
				t.Setenv("POLICE_CA_BUNDLE", b.path(t))

				stdout, stderr, err := runWithStdin(t, guardCtx(t), readFails{t}, m.args...)
				if !errors.Is(err, errUsage) {
					t.Fatalf("err = %v, want an error wrapping errUsage\nstderr:\n%s", err, stderr)
				}
				if !strings.Contains(err.Error(), "POLICE_CA_BUNDLE") {
					t.Errorf("err = %v, want it to name POLICE_CA_BUNDLE", err)
				}
				for _, leak := range []string{b.leak, "-----BEGIN"} {
					if leak != "" && strings.Contains(err.Error(), leak) {
						t.Errorf("err = %v, shows %q from the bundle", err, leak)
					}
				}
				if stdout != "" {
					t.Errorf("stdout = %q, want nothing for a usage error", stdout)
				}
				if n := len(s.Requests()); n != 0 {
					t.Errorf("%d requests to GitLab, want none", n)
				}
			})
		}
	}
}

// mainArgsEnv, when set, makes TestMainBadCABundle run main with its words as
// the arguments, in the child process the test starts.
const mainArgsEnv = "POLICE_TEST_MAIN_ARGS"

// TestMainBadCABundle checks what a user sees for a bad POLICE_CA_BUNDLE: exit
// code 2 and stderr naming the variable. Main exits, so it runs in a child process.
func TestMainBadCABundle(t *testing.T) {
	if args := os.Getenv(mainArgsEnv); args != "" {
		os.Args = append([]string{"police"}, strings.Fields(args)...)
		main()
		return
	}
	missing := filepath.Join(t.TempDir(), "no-such.pem")
	for _, args := range []string{"review", "review --mr g/p!1"} {
		t.Run(args, func(t *testing.T) {
			cmd := exec.CommandContext(guardCtx(t), os.Args[0], "-test.run=^TestMainBadCABundle$")
			// Later entries win, so these override whatever the shell has set.
			cmd.Env = append(os.Environ(), mainArgsEnv+"="+args, "POLICE_CA_BUNDLE="+missing,
				"POLICE_MODEL_URL=http://127.0.0.1:1/v1", "POLICE_MODEL=m", "POLICE_MODEL_API_KEY=", "POLICE_TIMEOUT=",
				"POLICE_GITLAB_URL=http://127.0.0.1:1", "POLICE_GITLAB_TOKEN=x", "CI_SERVER_URL=")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr

			err := cmd.Run()
			exit, ok := errors.AsType[*exec.ExitError](err)
			if !ok || exit.ExitCode() != exitUsage {
				t.Fatalf("err = %v, want exit code %d\nstdout:\n%s\nstderr:\n%s", err, exitUsage, stdout.String(), stderr.String())
			}
			if got := stderr.String(); !strings.HasPrefix(got, "police: ") || !strings.Contains(got, "POLICE_CA_BUNDLE") {
				t.Errorf("stderr = %q, want a police: line naming POLICE_CA_BUNDLE", got)
			}
		})
	}
}

// recorder is an http.RoundTripper that records each request and hands it to
// next, so a test sees where a client sent it without any network.
type recorder struct {
	next http.RoundTripper

	mu   sync.Mutex
	reqs []recorded
}

type recorded struct {
	host, path string
	header     http.Header
	body       []byte
}

func (rt *recorder) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = io.ReadAll(r.Body); err != nil {
			return nil, err
		}
		r.Body.Close()
	}
	rt.mu.Lock()
	rt.reqs = append(rt.reqs, recorded{host: r.URL.Host, path: r.URL.Path, header: r.Header.Clone(), body: body})
	rt.mu.Unlock()
	sent := r.Clone(r.Context())
	sent.Body = io.NopCloser(bytes.NewReader(body))
	return rt.next.RoundTrip(sent)
}

func (rt *recorder) requests() []recorded {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]recorded(nil), rt.reqs...)
}

// roundTripFunc lets a function serve as an http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// cannedModel answers every chat request with reply, whatever host it names.
func cannedModel(reply string) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		writeReply(rec, reply)
		res := rec.Result()
		res.Request = r
		return res, nil
	})
}

// TestNewModel checks where the model settings come from, a flag beating its
// variable, and that the client sends through the given http.Client.
func TestNewModel(t *testing.T) {
	const (
		flagURL = "http://flag.example/v1"
		envURL  = "http://env.example/v1"
	)
	tests := []struct {
		name               string
		flagURL, flagModel string
		env                map[string]string
		wantHost           string
		wantModel          string
		wantAuth           string // the Authorization header
	}{
		{name: "flags", flagURL: flagURL, flagModel: "flag-model", wantHost: "flag.example", wantModel: "flag-model"},
		{name: "environment", env: map[string]string{"POLICE_MODEL_URL": envURL, "POLICE_MODEL": "env-model"},
			wantHost: "env.example", wantModel: "env-model"},
		{name: "flags beat environment", flagURL: flagURL, flagModel: "flag-model",
			env:      map[string]string{"POLICE_MODEL_URL": envURL, "POLICE_MODEL": "env-model"},
			wantHost: "flag.example", wantModel: "flag-model"},
		{name: "URL flag, model from the environment", flagURL: flagURL,
			env:      map[string]string{"POLICE_MODEL_URL": envURL, "POLICE_MODEL": "env-model"},
			wantHost: "flag.example", wantModel: "env-model"},
		{name: "model flag, URL from the environment", flagModel: "flag-model",
			env:      map[string]string{"POLICE_MODEL_URL": envURL, "POLICE_MODEL": "env-model"},
			wantHost: "env.example", wantModel: "flag-model"},
		{name: "API key", flagURL: flagURL, flagModel: "flag-model", env: map[string]string{"POLICE_MODEL_API_KEY": "key-123"},
			wantHost: "flag.example", wantModel: "flag-model", wantAuth: "Bearer key-123"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noModelEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			rec := &recorder{next: cannedModel(`{"findings": []}`)}

			client, name, err := newModel(tt.flagURL, tt.flagModel, &http.Client{Transport: rec})
			if err != nil {
				t.Fatal(err)
			}
			if name != tt.wantModel {
				t.Errorf("model name = %q, want %q", name, tt.wantModel)
			}
			if _, err := client.Complete(t.Context(), llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "x"}}, JSON: true}); err != nil {
				t.Fatal(err)
			}
			reqs := rec.requests()
			if len(reqs) != 1 {
				t.Fatalf("%d requests through the given client, want 1", len(reqs))
			}
			r := reqs[0]
			var body struct {
				Model string `json:"model"`
			}
			if err := json.Unmarshal(r.body, &body); err != nil {
				t.Fatalf("request body is not JSON: %v\n%s", err, r.body)
			}
			if r.host != tt.wantHost || r.path != "/v1/chat/completions" || body.Model != tt.wantModel {
				t.Errorf("request to %s%s for model %q, want %s/v1/chat/completions for %q", r.host, r.path, body.Model, tt.wantHost, tt.wantModel)
			}
			if got := r.header.Get("Authorization"); got != tt.wantAuth {
				t.Errorf("Authorization = %q, want %q", got, tt.wantAuth)
			}
		})
	}
}

// TestNewModelErrors checks that a missing or bad model setting is a usage
// error, with the message police review gave before.
func TestNewModelErrors(t *testing.T) {
	const noModel = "invalid usage: no model: set --model-url and --model, or POLICE_MODEL_URL and POLICE_MODEL"
	_, badURL := openai.New(openai.Config{BaseURL: "localhost:11434/v1", Model: "m"})
	if badURL == nil {
		t.Fatal("openai.New accepted a URL without a scheme")
	}
	tests := []struct {
		name               string
		flagURL, flagModel string
		env                map[string]string
		want               string
	}{
		{name: "nothing set", want: noModel},
		{name: "no model name", flagURL: "http://x/v1", want: noModel},
		{name: "no URL", env: map[string]string{"POLICE_MODEL": "m"}, want: noModel},
		{name: "only the API key", env: map[string]string{"POLICE_MODEL_API_KEY": "key-123"}, want: noModel},
		{name: "bad URL", flagURL: "localhost:11434/v1", flagModel: "m", want: "invalid usage: " + badURL.Error()},
		{name: "bad URL from the environment", env: map[string]string{"POLICE_MODEL_URL": "localhost:11434/v1", "POLICE_MODEL": "m"},
			want: "invalid usage: " + badURL.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noModelEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			client, name, err := newModel(tt.flagURL, tt.flagModel, nil)
			if !errors.Is(err, errUsage) || err.Error() != tt.want {
				t.Errorf("err = %v, want %q wrapping errUsage", err, tt.want)
			}
			if client != nil || name != "" {
				t.Errorf("got client %v and name %q, want neither", client, name)
			}
		})
	}
}

// TestNewGitLab checks where the GitLab address comes from, POLICE_GITLAB_URL
// beating CI_SERVER_URL, and that the client sends the token through the given
// http.Client.
func TestNewGitLab(t *testing.T) {
	tests := []struct {
		name     string
		police   string // POLICE_GITLAB_URL
		ci       string // CI_SERVER_URL
		wantHost string
	}{
		{name: "POLICE_GITLAB_URL", police: "http://police.example", wantHost: "police.example"},
		{name: "CI_SERVER_URL fallback", ci: "http://ci.example", wantHost: "ci.example"},
		{name: "POLICE_GITLAB_URL beats CI_SERVER_URL", police: "http://police.example", ci: "http://ci.example", wantHost: "police.example"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noModelEnv(t)
			t.Setenv("POLICE_GITLAB_URL", tt.police)
			t.Setenv("CI_SERVER_URL", tt.ci)
			t.Setenv("POLICE_GITLAB_TOKEN", gitlabtest.Token)
			s := gitlabtest.New(t)
			s.AddMR("g/p", 1, gitlabtest.MR{Title: "Add x", TargetBranch: "main", Refs: mrRefs, Files: gitlabtest.FilesFromGitDiff(oneFile)})
			rec := &recorder{next: s.HTTPClient().Transport}

			gl, err := newGitLab(&http.Client{Transport: rec})
			if err != nil {
				t.Fatal(err)
			}
			mr, err := gl.MergeRequest(t.Context(), review.MRRef{Project: "g/p", IID: 1})
			if err != nil || mr.Title != "Add x" {
				t.Fatalf("MergeRequest = %+v, %v; want the fake's merge request", mr, err)
			}
			reqs := rec.requests()
			if len(reqs) == 0 {
				t.Fatal("no requests through the given client")
			}
			for _, r := range reqs {
				if r.host != tt.wantHost || r.header.Get("Private-Token") != gitlabtest.Token {
					t.Errorf("request to %s%s with the token %v, want %s with the token", r.host, r.path, r.header.Get("Private-Token") != "", tt.wantHost)
				}
			}
		})
	}
}

// TestNewGitLabErrors checks that a missing or bad GitLab setting is a usage
// error, with the message police review --mr gave before.
func TestNewGitLabErrors(t *testing.T) {
	const (
		noURL   = "invalid usage: no GitLab URL: set POLICE_GITLAB_URL, such as https://gitlab.com (a GitLab CI job uses CI_SERVER_URL)"
		noToken = "invalid usage: no GitLab token: set POLICE_GITLAB_TOKEN to a token with the api scope"
	)
	_, noScheme := gitlab.New(gitlab.Config{BaseURL: "gitlab.example.com", Token: "t"})
	_, spaced := gitlab.New(gitlab.Config{BaseURL: "https://gitlab.example.com", Token: "tok en"})
	if noScheme == nil || spaced == nil {
		t.Fatalf("gitlab.New accepted a bad setting: %v, %v", noScheme, spaced)
	}
	tests := []struct {
		name   string
		police string // POLICE_GITLAB_URL
		ci     string // CI_SERVER_URL
		token  string // POLICE_GITLAB_TOKEN
		want   string
	}{
		{name: "no URL", token: "t", want: noURL},
		{name: "no URL and no token", want: noURL},
		{name: "no token", police: "https://gitlab.example.com", want: noToken},
		{name: "no token, CI_SERVER_URL", ci: "https://gitlab.example.com", want: noToken},
		{name: "blank token", police: "https://gitlab.example.com", token: " \n", want: noToken},
		{name: "URL without a scheme", police: "gitlab.example.com", token: "t", want: "invalid usage: " + noScheme.Error()},
		{name: "token with a space", police: "https://gitlab.example.com", token: "tok en", want: "invalid usage: " + spaced.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noModelEnv(t)
			t.Setenv("POLICE_GITLAB_URL", tt.police)
			t.Setenv("CI_SERVER_URL", tt.ci)
			t.Setenv("POLICE_GITLAB_TOKEN", tt.token)

			gl, err := newGitLab(nil)
			if !errors.Is(err, errUsage) || err.Error() != tt.want {
				t.Errorf("err = %v, want %q wrapping errUsage", err, tt.want)
			}
			if gl != nil {
				t.Errorf("got a client, want none")
			}
		})
	}
}

// TestParseTimeout checks that --timeout beats POLICE_TIMEOUT, that empty or
// 0 means no limit, and that a bad value is a usage error that quotes it.
func TestParseTimeout(t *testing.T) {
	bad := func(value string) string {
		return fmt.Sprintf("invalid usage: --timeout must be a duration such as 25m, got %q", value)
	}
	tests := []struct {
		name    string
		flag    string
		env     string // POLICE_TIMEOUT
		want    time.Duration
		wantErr string // the whole message; "" for none
	}{
		{name: "neither"},
		{name: "flag", flag: "25m", want: 25 * time.Minute},
		{name: "environment", env: "10s", want: 10 * time.Second},
		{name: "flag beats environment", flag: "1m", env: "50ms", want: time.Minute},
		{name: "flag beats a bad environment", flag: "1m", env: "abc", want: time.Minute},
		{name: "flag 0 beats environment", flag: "0", env: "50ms"},
		{name: "environment 0", env: "0"},
		{name: "not a duration", flag: "abc", wantErr: bad("abc")},
		{name: "no unit", flag: "25", wantErr: bad("25")},
		{name: "negative", flag: "-1s", wantErr: bad("-1s")},
		{name: "bad environment", env: "abc", wantErr: bad("abc")},
		{name: "negative environment", env: "-5m", wantErr: bad("-5m")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("POLICE_TIMEOUT", tt.env)
			got, err := parseTimeout(tt.flag)
			if tt.wantErr == "" {
				if err != nil || got != tt.want {
					t.Errorf("parseTimeout(%q) = %v, %v; want %v, nil", tt.flag, got, err, tt.want)
				}
				return
			}
			if !errors.Is(err, errUsage) || err.Error() != tt.wantErr || got != 0 {
				t.Errorf("parseTimeout(%q) = %v, %v; want 0 and %q wrapping errUsage", tt.flag, got, err, tt.wantErr)
			}
		})
	}
}
