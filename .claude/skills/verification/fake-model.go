// Fake-model serves an OpenAI-compatible chat API with a canned reply, so the
// police binary can be run end to end without a real model.
//
//	go run .claude/skills/verification/fake-model.go -reply reply.json
//
// The first line it prints is the base URL to use as POLICE_MODEL_URL.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type choice struct {
	Message      message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

type response struct {
	Choices []choice `json:"choices"`
	Usage   usage    `json:"usage"`
}

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "address to listen on; port 0 picks a free one")
	replyFile := flag.String("reply", "", `file holding the model's reply text (default {"findings": []})`)
	status := flag.Int("status", http.StatusOK, "HTTP status to answer with, such as 500 to exercise retries")
	delay := flag.Duration("delay", 0, "wait this long before answering, to exercise timeouts and cancellation")
	flag.Parse()

	reply := `{"findings": []}`
	if *replyFile != "" {
		b, err := os.ReadFile(*replyFile)
		if err != nil {
			log.Fatal(err)
		}
		reply = string(b)
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("http://%s/v1\n", ln.Addr())

	// Handlers run concurrently, so the counts must be atomic. max shows the
	// most requests police had open at once, which --concurrency bounds.
	var requests, inFlight, peak atomic.Int64
	http.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		now := inFlight.Add(1)
		defer inFlight.Add(-1)
		log.Printf("request %d in_flight=%d max=%d", n, now, raise(&peak, now))
		// The server only notices a client hanging up once the body is read.
		io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(*delay):
		case <-r.Context().Done():
			log.Printf("request %d: the client gave up", n)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if *status != http.StatusOK {
			w.WriteHeader(*status)
			fmt.Fprintf(w, `{"error": {"message": "fake-model: status %d"}}`, *status)
			return
		}
		res := response{
			Choices: []choice{{Message: message{Role: "assistant", Content: reply}, FinishReason: "stop"}},
			Usage:   usage{PromptTokens: 50, CompletionTokens: 20},
		}
		if err := json.NewEncoder(w).Encode(res); err != nil {
			log.Printf("request %d: %v", n, err)
		}
	})
	log.Fatal(http.Serve(ln, nil))
}

// raise sets peak to v if v is higher, and returns the peak.
func raise(peak *atomic.Int64, v int64) int64 {
	for {
		p := peak.Load()
		if v <= p {
			return p
		}
		if peak.CompareAndSwap(p, v) {
			return v
		}
	}
}
