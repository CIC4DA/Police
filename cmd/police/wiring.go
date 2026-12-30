package main

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/CIC4DA/police/internal/gitlab"
	"github.com/CIC4DA/police/internal/llm/openai"
)

// httpClient returns a client that trusts the certificates in POLICE_CA_BUNDLE
// as well as the system's, or nil when the variable is unset.
func httpClient() (*http.Client, error) {
	path := os.Getenv("POLICE_CA_BUNDLE")
	if path == "" {
		return nil, nil // nil leaves each client its own default, as before the variable existed
	}
	// A GitLab variable of type Variable holds the PEM itself, which a read
	// error would echo unmasked.
	if strings.Contains(path, "-----BEGIN") || strings.ContainsAny(path, "\r\n") {
		return nil, fmt.Errorf("%w: POLICE_CA_BUNDLE holds PEM text, not a file's path; in GitLab CI make it a variable of type File", errUsage)
	}
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: POLICE_CA_BUNDLE: reading the CA bundle: %w", errUsage, err)
	}
	// Extra certificates are added to the system's, so public hosts still verify.
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	// The file's contents are never shown: a wrong path could name a secret.
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%w: POLICE_CA_BUNDLE: no PEM certificates in %s", errUsage, path)
	}
	// A clone keeps the default proxy settings and timeouts.
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: t}, nil
}

// newModel reads the model settings (the flag values win over POLICE_MODEL_URL
// and POLICE_MODEL; the API key comes from POLICE_MODEL_API_KEY only) and
// returns the client and the model's name.
func newModel(modelURL, model string, hc *http.Client) (*openai.Client, string, error) {
	// The API key is read from the environment only, so it stays out of shell
	// history and out of the process list.
	cfg := openai.Config{
		BaseURL:    cmp.Or(modelURL, os.Getenv("POLICE_MODEL_URL")),
		Model:      cmp.Or(model, os.Getenv("POLICE_MODEL")),
		APIKey:     os.Getenv("POLICE_MODEL_API_KEY"),
		HTTPClient: hc,
	}
	if cfg.BaseURL == "" || cfg.Model == "" {
		return nil, "", fmt.Errorf("%w: no model: set --model-url and --model, or POLICE_MODEL_URL and POLICE_MODEL", errUsage)
	}
	client, err := openai.New(cfg)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", errUsage, err)
	}
	return client, cfg.Model, nil
}

// newGitLab reads POLICE_GITLAB_URL (falling back to CI_SERVER_URL) and
// POLICE_GITLAB_TOKEN. Every mistake in them is a usage error, so a
// misconfigured CI job exits with 2.
func newGitLab(hc *http.Client) (*gitlab.Client, error) {
	// GitLab CI always sets CI_SERVER_URL, so a CI job needs no URL of its own.
	baseURL := cmp.Or(os.Getenv("POLICE_GITLAB_URL"), os.Getenv("CI_SERVER_URL"))
	if baseURL == "" {
		return nil, fmt.Errorf("%w: no GitLab URL: set POLICE_GITLAB_URL, such as https://gitlab.com (a GitLab CI job uses CI_SERVER_URL)", errUsage)
	}
	// The token is read from the environment only, so it stays out of shell
	// history and out of the process list.
	token := os.Getenv("POLICE_GITLAB_TOKEN")
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("%w: no GitLab token: set POLICE_GITLAB_TOKEN to a token with the api scope", errUsage)
	}
	gl, err := gitlab.New(gitlab.Config{BaseURL: baseURL, Token: token, HTTPClient: hc})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUsage, err)
	}
	return gl, nil
}

// parseTimeout returns the --timeout flag's value, or POLICE_TIMEOUT's when the
// flag is empty; 0 means no limit.
func parseTimeout(flagValue string) (time.Duration, error) {
	// An empty or 0 timeout means no limit, as before the flag existed.
	value := cmp.Or(flagValue, os.Getenv("POLICE_TIMEOUT"))
	if value == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%w: --timeout must be a duration such as 25m, got %q", errUsage, value)
	}
	return d, nil
}
