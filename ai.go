package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode"
)

type Function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type ToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function Function `json:"function"`
}
type Message struct {
	Role    string     `json:"role"`
	Content string     `json:"content,omitempty"`
	Calls   []ToolCall `json:"tool_calls,omitempty"`
	CallID  string     `json:"tool_call_id,omitempty"`
}
type Tool struct {
	Type     string         `json:"type"`
	Function ToolDefinition `json:"function"`
}
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}
type AI interface {
	Profile() string
	Embed(context.Context, []string, bool) ([][]float32, error)
	Chat(context.Context, []Message, []Tool) (Message, error)
}
type MockAI struct{}

func (MockAI) Profile() string { return "mock-hash-v1" }
func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}
func (MockAI) Embed(ctx context.Context, ss []string, _ bool) ([][]float32, error) {
	out := make([][]float32, len(ss))
	for i, s := range ss {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		v := make([]float32, dim)
		for _, word := range words(s) {
			h := sha256.Sum256([]byte(word))
			v[int(binary.BigEndian.Uint32(h[:4])%dim)]++
		}
		var n float64
		for _, f := range v {
			n += float64(f * f)
		}
		if n == 0 {
			v[0] = 1
			n = 1
		}
		for j := range v {
			v[j] /= float32(math.Sqrt(n))
		}
		out[i] = v
	}
	return out, nil
}

// The key-free demo is explicitly extractive, never masquerading as a real LLM.
func (MockAI) Chat(_ context.Context, history []Message, _ []Tool) (Message, error) {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != "tool" {
			continue
		}
		var ps []Passage
		if json.Unmarshal([]byte(history[i].Content), &ps) == nil && len(ps) > 0 {
			a, _ := json.Marshal(Answer{Text: ps[0].Text, Citations: []int64{ps[0].ID}})
			return Message{Role: "assistant", Content: string(a)}, nil
		}
	}
	return Message{Role: "assistant", Content: `{"answer":"No relevant evidence was found.","citations":[]}`}, nil
}

type allowance interface {
	Reserve(context.Context, string, int64) error
}
type HostedAI struct {
	groqKey, cfToken, account string
	ledger                    allowance
	client                    *http.Client
}

func newHostedAI(groq, token, account string, ledger allowance) *HostedAI {
	return &HostedAI{groqKey: groq, cfToken: token, account: account, ledger: ledger,
		client: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (*HostedAI) Profile() string { return "cloudflare-qwen3-embedding-0.6b-v1" }
func (a *HostedAI) post(ctx context.Context, path, token, kind string, body any, dst any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return errors.New("invalid provider request")
	}
	// This is a conservative serialized-input byte allowance, not a pricing
	// calculation. Provider free-only account settings remain required.
	units := int64(len(data))
	if kind == "chat" {
		units += 4800
	}
	if err = a.ledger.Reserve(ctx, kind, units); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(data))
	if err != nil {
		return errors.New("provider request unavailable")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return errors.New("provider unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode == 402 || res.StatusCode == 429 {
		return errQuota
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("provider request failed (HTTP %d)", res.StatusCode)
	}
	const maxResponse = 2 << 20
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil || len(raw) > maxResponse {
		return errors.New("provider response too large")
	}
	if json.Unmarshal(raw, dst) != nil {
		return errors.New("invalid provider response")
	}
	return nil
}
func (a *HostedAI) Embed(ctx context.Context, ss []string, query bool) ([][]float32, error) {
	if len(ss) == 0 || len(ss) > 12 {
		return nil, errors.New("invalid embedding batch")
	}
	var response struct {
		Success bool `json:"success"`
		Result  struct {
			Data [][]float32 `json:"data"`
		} `json:"result"`
	}
	in := map[string]any{"text": ss}
	if query {
		in = map[string]any{"queries": ss, "instruction": "Retrieve relevant document passages answering the query."}
	}
	err := a.post(ctx, "https://api.cloudflare.com/client/v4/accounts/"+a.account+"/ai/run/@cf/qwen/qwen3-embedding-0.6b", a.cfToken, "embed", in, &response)
	if err != nil {
		return nil, err
	}
	if !response.Success || len(response.Result.Data) != len(ss) {
		return nil, errors.New("invalid embedding response")
	}
	for _, v := range response.Result.Data {
		if _, err = vectorLiteral(v); err != nil {
			return nil, err
		}
	}
	return response.Result.Data, nil
}
func (a *HostedAI) Chat(ctx context.Context, m []Message, tools []Tool) (Message, error) {
	in := map[string]any{"model": "openai/gpt-oss-20b", "messages": m, "max_completion_tokens": 1200, "reasoning_effort": "low", "temperature": 0}
	if len(tools) > 0 {
		in["tools"] = tools
		in["tool_choice"] = "auto"
	}
	var out struct {
		Choices []struct {
			Message Message `json:"message"`
		} `json:"choices"`
	}
	if err := a.post(ctx, "https://api.groq.com/openai/v1/chat/completions", a.groqKey, "chat", in, &out); err != nil {
		return Message{}, err
	}
	if len(out.Choices) != 1 {
		return Message{}, errors.New("invalid model response")
	}
	return out.Choices[0].Message, nil
}
