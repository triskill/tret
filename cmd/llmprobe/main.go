package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/triskill/tret/pkg/llm"
)

func main() {
	p := llm.Profile{BaseURL: "http://localhost:11434/v1", Model: "qwen3:4b", APIKey: ""}
	client := llm.NewClient()
	maxTok := 2048
	n := 2
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
			defer cancel()
			res, err := client.Complete(ctx, p, llm.Request{
				Messages:  []llm.Message{{"role": "user", "content": "Reply with exactly: TRIAGE-OK"}},
				MaxTokens: &maxTok,
			})
			finish := ""
			if res != nil {
				finish = res.FinishReason
			}
			fmt.Printf("req%d elapsed=%s err=%v finish=%s\n", i, time.Since(start).Round(time.Millisecond), err, finish)
		}(i)
	}
	wg.Wait()
}
