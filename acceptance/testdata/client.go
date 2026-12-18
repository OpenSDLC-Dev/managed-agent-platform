// Adapted from claude-cookbooks/managed_agents/CMA_prompt_versioning_and_rollback.ipynb.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	client := sdk.NewClient(option.WithoutEnvironmentDefaults(),
		option.WithBaseURL(os.Getenv("ANTHROPIC_BASE_URL")),
		option.WithAPIKey(os.Getenv("ANTHROPIC_API_KEY")), option.WithMaxRetries(0))

	env := must(client.Beta.Environments.New(ctx, sdk.BetaEnvironmentNewParams{Name: "ticket-triage"}))
	const original = "Route usage invoice questions to billing."
	const revised = "Route usage invoice questions to api-platform."
	agent := must(client.Beta.Agents.New(ctx, sdk.BetaAgentNewParams{
		Name: "triage", Model: sdk.BetaManagedAgentsModelConfigParams{ID: "triage-model"},
		System: sdk.String(original),
	}))
	updated := must(client.Beta.Agents.Update(ctx, agent.ID, sdk.BetaAgentUpdateParams{
		Version: sdk.Int(agent.Version), System: sdk.String(revised),
	}))
	if agent.Version != 1 || updated.Version != 2 || updated.System != revised {
		log.Fatal("agent update did not produce the revised version")
	}

	pages := client.Beta.Agents.Versions.ListAutoPaging(ctx, agent.ID, sdk.BetaAgentVersionListParams{Limit: sdk.Int(1)})
	for i, system := range []string{revised, original} {
		if !pages.Next() || pages.Current().Version != int64(2-i) || pages.Current().System != system {
			log.Fatalf("wrong snapshot on page %d: %v", i+1, pages.Err())
		}
	}
	if pages.Next() || pages.Err() != nil {
		log.Fatalf("version history did not end after two pages: %v", pages.Err())
	}

	pin := fmt.Sprintf(`{"type":"agent","id":%q,"version":1}`, agent.ID)
	id := createSession(ctx, "--agent", pin, "--environment-id", env.ID)
	session := must(client.Beta.Sessions.Get(ctx, id, sdk.BetaSessionGetParams{}))
	if session.Agent.ID != agent.ID || session.Agent.Version != 1 || session.Agent.System != original {
		log.Fatal("session did not resolve the pinned prompt after the update")
	}
}

func createSession(ctx context.Context, args ...string) string {
	cmd := exec.CommandContext(ctx, "./ant", append([]string{"--base-url", os.Getenv("ANTHROPIC_BASE_URL"),
		"--format", "json", "beta:sessions", "create"}, args...)...)
	cmd.Stderr = os.Stderr
	var result struct{ ID string }
	if err := json.Unmarshal(must(cmd.Output()), &result); err != nil || result.ID == "" {
		log.Fatalf("ant returned no session ID: %v", err)
	}
	return result.ID
}

func must[T any](value T, err error) T {
	if err != nil {
		log.Fatal(err)
	}
	return value
}
