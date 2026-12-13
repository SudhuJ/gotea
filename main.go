package main

import (
	"bufio"
	"context"
	"encoding/json"

	// "errors"
	"fmt"
	"os"

	// "github.com/charmbracelet/openai-go"
	"github.com/invopop/jsonschema"
	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
)

type Agent struct {
	client 		   openai.Client
	getUserMessage func() (string, bool)
	model string
	tools []ToolDefinition
}

func NewAgent(client openai.Client, getUserMessage func() (string, bool), model string, tools []ToolDefinition) *Agent {
	return &Agent{
		client: client,
		getUserMessage: getUserMessage,
		model: model,
		tools: tools,
	}
}

func main() {
	apiKey := os.Getenv("LLM_API_KEY")   // optional for Ollama
	if apiKey == "" {
			apiKey = "ollama" // SDK needs non-empty; Ollama ignores it
	}
	baseURL := os.Getenv("LLM_BASE_URL")
	if baseURL == "" {
			baseURL = "http://localhost:11434/v1"
	}
	model := os.Getenv("LLM_MODEL")
	if model == "" {
		model = "llama3.2:3b"
	}
	client := openai.NewClient(
		option.WithAPIKey(apiKey),
			option.WithBaseURL(baseURL),
	)
	scanner := bufio.NewScanner(os.Stdin)
	getUserMessage := func() (string, bool) {
		if !scanner.Scan() {
			return "", false
		}
		return scanner.Text(), true
	}
	tools := []ToolDefinition{ReadFileDefinition}
	agent := NewAgent(client, getUserMessage, model, tools)
	err := agent.Run(context.TODO())
	if err != nil {
		fmt.Printf("Error: %s\n", err.Error())
	}
}

func (a *Agent) Run(ctx context.Context) error {
	conversation := []openai.ChatCompletionMessageParamUnion{}
	fmt.Printf("Chat with %s (use 'Ctrl-C' to quit)\n", a.model)
	readUserInput := true
	for {
		if readUserInput {
			fmt.Print("\\u001b[94mYou\\u001b[0m: ")
			userInput, ok := a.getUserMessage()
			if !ok {
				break
			}
			userMessage := openai.UserMessage(openai.NewTextBlock(userInput))
			conversation = append(conversation, userMessage)
		}
		fmt.Print("\u001b[94mYou\u001b[0m: ")
		userInput, ok := a.getUserMessage()
		if !ok {
			break
		}
		conversation = append(conversation, openai.UserMessage(userInput))
		responseMessage, err := a.runInference(ctx, conversation)
		if err != nil {
			return err
		}
		conversation = append(conversation, openai.AssistantMessage(responseMessage.Content))
		fmt.Printf("\u001b[93m%s\u001b[0m: %s\n", a.model, responseMessage.Content)
	}
	return nil
}




type ToolDefinition struct {
	Name string
	Description string
	InputSchema openai.FunctionParameters
	Function func(input json.RawMessage) (string, error)
}

func (a *Agent) runInference(ctx context.Context, conversation []openai.ChatCompletionMessageParamUnion) (openai.ChatCompletionMessage, error) {
	aiTools := []openai.ChatCompletionToolParam{}
	for _, tool := range a.tools {
		aiTools = append(aiTools, openai.ChatCompletionToolParam{
				Function: openai.FunctionDefinitionParam{
				Name: tool.Name,
				Description: openai.String(tool.Description),
				Parameters: tool.InputSchema,
			},
		})
	}
	resp, err := a.client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams {
		Model: openai.ChatModel(a.model),
		Messages: conversation,
		Tools: aiTools,
	})
	if err != nil {
		return openai.ChatCompletionMessage{}, err
	}
	fmt.Printf("Response Finished: %s\n", resp.Choices[0].FinishReason)
	return resp.Choices[0].Message, nil
}

var ReadFileDefinition = ToolDefinition{
	Name: "read_file",
	Description: "Read the contents of a given relative file path. Use this when you want to see what's inside a file. Do not use this with directory names.",
	InputSchema: ReadFileInputSchema,
	Function: ReadFile,
}

type ReadFileInput struct {
	Path string `json:"path" jsonschema_description:"The relative path of a file in the working directory"`
}

var ReadFileInputSchema = GenerateSchema[ReadFileInput]()

func ReadFile(input json.RawMessage) (string, error) {
	readFileInput := ReadFileInput{}
	err := json.Unmarshal(input, &readFileInput)
	if err != nil {
		panic(err)
	}
	content, err := os.ReadFile(readFileInput.Path)
	if err != nil {
		return "", err
	}
	return string(content), nil
}

func GenerateSchema[T any] () openai.FunctionParameters {
	reflector := jsonschema.Reflector{
		AllowAdditionalProperties: false,
		DoNotReference: true,
	}
	var v T
	schema := reflector.Reflect(v)
	b, err := json.Marshal(schema)
	if err != nil {
		panic(err)
	}
	var params openai.FunctionParameters
	if err := json.Unmarshal(b, &params); err != nil {
		panic(err)
	}
	return params
}
