package openai_test

import (
	"context"
	"fmt"
	"log"

	"github.com/CIC4DA/police/internal/llm"
	"github.com/CIC4DA/police/internal/llm/openai"
)

// With no "// Output:" comment, go test compiles this example but doesn't run it:
// it needs a live server.
func ExampleClient_Complete() {
	c, err := openai.New(openai.Config{
		BaseURL: "http://localhost:11434/v1",
		Model:   "qwen2.5-coder:7b",
	})
	if err != nil {
		log.Fatal(err)
	}

	resp, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "You review Go code. Be brief."},
			{Role: llm.RoleUser, Content: "f, _ := os.Create(name)\ndefer f.Close()"},
		},
		Temperature: new(0.0),
	})
	if err != nil {
		log.Fatal(err)
	}
	if resp.FinishReason == "length" {
		fmt.Println("(the reply was cut short)")
	}
	fmt.Println(resp.Text)
}
