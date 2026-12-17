// Package llm holds the types every model adapter shares: a request made of
// chat messages, and the model's reply. Each adapter, such as
// internal/llm/openai, turns them into its own API's JSON.
package llm

// Role says who wrote a message in a chat.
type Role string

// The roles a message can have.
const (
	RoleSystem    Role = "system"    // instructions that set up the model's task
	RoleUser      Role = "user"      // the input to work on, such as a diff to review
	RoleAssistant Role = "assistant" // an earlier reply from the model
)

// Message is one message in a chat.
type Message struct {
	Role    Role
	Content string
}

// Request is one call to a model.
type Request struct {
	Messages []Message

	// Temperature controls how random the reply is, from 0 (always the most
	// likely next token) upwards. Nil leaves it to the server's default; set
	// it with new, as in new(0.0). Some models accept only their default.
	Temperature *float64

	// JSON asks the server to reply with a single JSON object. Not every
	// server supports it, so the prompt should ask for JSON too.
	JSON bool

	// MaxTokens caps the reply's length; 0 leaves it to the server. A reply cut
	// short ends with FinishReason "length".
	MaxTokens int
}

// Response is a model's reply to a Request.
type Response struct {
	Text string

	// FinishReason says why the model stopped: "stop" when it finished,
	// "length" when it ran out of tokens and Text is cut short.
	FinishReason string

	// Token counts as the server reports them; 0 if it doesn't.
	PromptTokens     int
	CompletionTokens int
}
