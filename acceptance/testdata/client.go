// Adapted from claude-cookbooks/managed_agents/CMA_prompt_versioning_and_rollback.ipynb.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := sdk.NewClient(option.WithoutEnvironmentDefaults(),
		option.WithBaseURL(os.Getenv("ANTHROPIC_BASE_URL")),
		option.WithAPIKey(os.Getenv("ANTHROPIC_API_KEY")), option.WithMaxRetries(0))

	checkWorkshopCleanup(ctx, client)
	env := must(client.Beta.Environments.New(ctx, sdk.BetaEnvironmentNewParams{Name: "ticket-triage"}))
	const original = "You triage tickets. The routing team for usage invoice questions is billing."
	const revised = "You triage tickets. The routing team for usage invoice questions is api-platform."
	agent := must(client.Beta.Agents.New(ctx, sdk.BetaAgentNewParams{
		Name: "triage", Model: sdk.BetaManagedAgentsModelConfigParams{ID: "triage-model"},
		System: sdk.String(original),
		Tools: []sdk.BetaAgentNewParamsToolUnion{{
			OfAgentToolset20260401: &sdk.BetaManagedAgentsAgentToolset20260401Params{Type: "agent_toolset_20260401"},
		}},
	}))
	updated := must(client.Beta.Agents.Update(ctx, agent.ID, sdk.BetaAgentUpdateParams{
		Version: sdk.Int(agent.Version), System: sdk.String(revised),
	}))
	if agent.Version != 1 || updated.Version != 2 || updated.System != revised {
		log.Fatal("agent update did not produce the revised version")
	}

	page := must(client.Beta.Agents.Versions.List(ctx, agent.ID, sdk.BetaAgentVersionListParams{Limit: sdk.Int(1)}))
	for i, system := range []string{revised, original} {
		if page == nil || len(page.Data) != 1 {
			log.Fatalf("expected one revision on page %d", i+1)
		}
		if snapshot := page.Data[0]; snapshot.Version != int64(2-i) || snapshot.System != system {
			log.Fatalf("wrong snapshot on page %d", i+1)
		}
		page = must(page.GetNextPage())
	}
	if page != nil {
		log.Fatal("version history did not end after two pages")
	}

	pin := fmt.Sprintf(`{"type":"agent","id":%q,"version":1}`, agent.ID)
	// Adapted from cwc-workshops/ship-your-first-managed-agent/solutions/agent.py.
	const incidentLog = "INC-2277 checkout deploy=a3f9c21 latency=high\n" +
		"INC-2276 inventory deploy=c81d4e7 latency=high\n"
	file := must(client.Beta.Files.Upload(ctx, sdk.BetaFileUploadParams{
		File: sdk.File(strings.NewReader(incidentLog), "app.log", "text/plain"),
	}))
	resource := fmt.Sprintf(`{"type":"file","file_id":%q,"mount_path":"app.log"}`, file.ID)
	id := createSession(ctx, "--agent", pin, "--environment-id", env.ID, "--resource", resource)
	session := must(client.Beta.Sessions.Get(ctx, id, sdk.BetaSessionGetParams{}))
	if session.Agent.ID != agent.ID || session.Agent.Version != 1 || session.Agent.System != original {
		log.Fatal("session did not resolve the pinned prompt after the update")
	}
	investigate(ctx, client, id)
	checkIncidentOutput(ctx, client, id)
}

// Adapted from cwc-workshops/ship-your-first-managed-agent/cleanup.py.
func checkWorkshopCleanup(ctx context.Context, client sdk.Client) {
	files := func(body string) []io.Reader {
		md := "---\nname: runbook\ndescription: Incident triage\n---\n" + body
		return []io.Reader{sdk.File(strings.NewReader(md), "runbook/SKILL.md", "text/markdown")}
	}
	skills := client.Beta.Skills
	skill := must(skills.New(ctx, sdk.BetaSkillNewParams{
		DisplayName: sdk.String("Incident triage"), Files: files("Read the incident log."),
	}))
	revision := must(skills.Versions.New(ctx, skill.ID, sdk.BetaSkillVersionNewParams{
		Files: files("Read the incident log and report the deploy hash."),
	}))
	version := must(skills.Versions.Delete(ctx, revision.ID, sdk.BetaSkillVersionDeleteParams{SkillID: skill.ID}))
	checkDeleted(version.ID, revision.ID, version, "SkillVersionID")
	deleted := must(skills.Delete(ctx, skill.ID, sdk.BetaSkillDeleteParams{}))
	checkDeleted(deleted.ID, skill.ID, deleted, "SkillID")

	envs := client.Beta.Environments
	env := must(envs.New(ctx, sdk.BetaEnvironmentNewParams{Name: "workshop-cleanup"}))
	removed := must(envs.Delete(ctx, env.ID, sdk.BetaEnvironmentDeleteParams{}))
	checkDeleted(removed.ID, env.ID, removed, "EnvironmentID")
}

// Older SDKs expose only ID. Check the decoded named field whenever the SDK declares it.
func checkDeleted(id, want string, response any, field string) {
	named := reflect.ValueOf(response).Elem().FieldByName(field)
	if want == "" || id != want || (named.IsValid() && named.String() != want) {
		log.Fatalf("delete %T: ID=%q %s=%q, want %q", response, id, field, named.String(), want)
	}
}

func investigate(ctx context.Context, client sdk.Client, id string) {
	events := client.Beta.Sessions.Events
	stream := events.StreamEvents(ctx, id, sdk.BetaSessionEventStreamParams{})
	defer stream.Close()
	const prompt = `Triage a usage invoice question. Take the routing team from your system instructions.
Use the read tool on /mnt/session/uploads/app.log to find the deploy hash for INC-2277.
After reading, use write to save only that hash to /mnt/session/outputs/deploy.txt.
Reply with one raw JSON object containing exactly two string fields, "team" and "deploy". No Markdown or prose.`
	must(events.Send(ctx, id, sdk.BetaSessionEventSendParams{
		Events: []sdk.BetaManagedAgentsEventParamsUnion{{
			OfUserMessage: &sdk.BetaManagedAgentsUserMessageEventParams{
				Type: "user.message",
				Content: []sdk.BetaManagedAgentsUserMessageEventParamsContentUnion{{
					OfText: &sdk.BetaManagedAgentsTextBlockParam{Type: "text", Text: prompt},
				}},
			},
		}},
	}))
	pendingReads := make(map[string]bool)
	var answer string
	var sawLog bool
	for stream.Next() {
		event := stream.Current()
		switch event.Type {
		case "agent.tool_use":
			if use := event.AsAgentToolUse(); use.Name == "read" && use.ID != "" {
				pendingReads[use.ID] = true
			}
		case "agent.tool_result":
			result := event.AsAgentToolResult()
			if !pendingReads[result.ToolUseID] {
				continue
			}
			delete(pendingReads, result.ToolUseID)
			if !result.IsError {
				for _, block := range result.Content {
					if strings.Contains(block.Text, "deploy=a3f9c21") {
						sawLog = true
					}
				}
			}
		case "agent.message":
			answer = ""
			for _, block := range event.AsAgentMessage().Content {
				answer += block.Text
			}
		case "session.status_idle":
			stop := event.AsSessionStatusIdle().StopReason.Type
			var verdict struct{ Team, Deploy string }
			if err := json.Unmarshal([]byte(answer), &verdict); err != nil || stop != "end_turn" ||
				!sawLog || verdict.Team != "billing" || verdict.Deploy != "a3f9c21" {
				log.Fatalf("incident result: stop=%s read=%t answer=%q", stop, sawLog, answer)
			}
			return
		case "session.error", "session.status_terminated":
			log.Fatalf("unexpected event %s", event.Type)
		}
	}
	log.Fatalf("stream closed before idle: %v", stream.Err())
}

// Adapted from the workshop's download_outputs. Idle can precede the output harvest.
func checkIncidentOutput(ctx context.Context, client sdk.Client, id string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		page := must(client.Beta.Files.List(ctx, sdk.BetaFileListParams{
			ScopeID: sdk.String(id), Betas: []sdk.AnthropicBeta{sdk.AnthropicBetaManagedAgents2026_04_01},
		}))
		for _, file := range page.Data {
			if file.Filename != "deploy.txt" {
				continue
			}
			if file.ID == "" || file.Scope.Type != "session" || file.Scope.ID != id || !file.Downloadable {
				log.Fatal("wrong incident file scope or availability")
			}
			data := ant(ctx, "beta:files", "download", "--file-id", file.ID, "--output", "-")
			if int64(len(data)) != file.SizeBytes {
				log.Fatalf("deploy.txt size mismatch: SDK reported %d bytes, ant downloaded %d", file.SizeBytes, len(data))
			}
			if strings.TrimSuffix(string(data), "\n") != "a3f9c21" {
				log.Fatal("deploy.txt contains the wrong deployment hash")
			}
			return
		}
		select {
		case <-ctx.Done():
			log.Fatal("missing incident file after idle")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func ant(ctx context.Context, args ...string) []byte {
	cmd := exec.CommandContext(ctx, "./ant", append([]string{"--base-url", os.Getenv("ANTHROPIC_BASE_URL")}, args...)...)
	cmd.Stderr = os.Stderr
	return must(cmd.Output())
}

func createSession(ctx context.Context, args ...string) string {
	out := ant(ctx, append([]string{"--format", "json", "beta:sessions", "create"}, args...)...)
	var result struct{ ID string }
	if err := json.Unmarshal(out, &result); err != nil || result.ID == "" {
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
