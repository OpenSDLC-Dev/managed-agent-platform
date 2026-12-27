package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
)

func TestPackageEnvironment(t *testing.T) {
	id := domain.NewID(domain.PrefixEnvironment)
	raw := `{"id":"` + id.String() + `","type":"environment","metadata":{"team":"local"},"archived_at":null,"config":{"type":"cloud","networking":{"type":"limited","allowed_hosts":["b.test","a.test"],"allow_mcp_servers":true,"allow_package_managers":true},"packages":{"go":["example.com/cli@v1.0.0"],"apt":["jq","less"],"npm":[],"type":"packages"}}}`
	got, cfg, err := packageEnvironment(strings.NewReader(raw))
	want := domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: domain.Networking{Type: domain.NetLimited, AllowedHosts: []string{"b.test", "a.test"}, AllowMCPServers: true, AllowPackageManagers: true}, Packages: map[string][]string{"go": {"example.com/cli@v1.0.0"}, "apt": {"jq", "less"}, "npm": {}}}
	if err != nil || got != id || !reflect.DeepEqual(cfg, want) {
		t.Fatalf("unexpected package environment: %v", err)
	}
	sdk := strings.Replace(raw, `"archived_at":null`, `"archived_at":""`, 1)
	if got, cfg, err := packageEnvironment(strings.NewReader(sdk)); err != nil || got != id || !reflect.DeepEqual(cfg, want) {
		t.Fatalf("Go SDK environment round trip: %v", err)
	}
	unicode := strings.Replace(raw, "less", "组件-café-📦", 1)
	if _, parsed, err := packageEnvironment(strings.NewReader(unicode)); err != nil || !reflect.DeepEqual(parsed.Packages["apt"], []string{"jq", "组件-café-📦"}) {
		t.Fatal("a Unicode package name must survive the key input")
	}
	for name, body := range map[string]string{
		"invalid UTF-8":       strings.Replace(raw, "less", "private-marker\xff", 1),
		"two environment ids": strings.Replace(raw, `"id":`, `"id":"private-marker","id":`, 1),
		"two package sets":    strings.Replace(raw, `"packages":`, `"packages":{"pip":["private-marker"]},"packages":`, 1),
		"two policies":        strings.Replace(raw, `"networking":`, `"networking":{"type":"unrestricted"},"networking":`, 1),
		"escaped manager":     strings.Replace(raw, `"apt":`, `"a\u0070t":["private-marker"],"apt":`, 1),
		"two dates":           strings.Replace(raw, `"archived_at":`, `"archived_at":"2026-11-05T12:00:00Z","archived_at":`, 1),
		"blank archive date":  strings.Replace(raw, "null", `" "`, 1),
		"empty":               "",
		"two responses":       raw + raw,
		"trailing text":       raw + " private-marker",
		"self-hosted":         strings.Replace(raw, `"cloud"`, `"self_hosted"`, 1),
		"wrong id":            strings.Replace(raw, id.String(), "invalid", 1),
		"unknown network":     strings.Replace(raw, `"limited"`, `"unknown"`, 1),
		"archived":            strings.Replace(raw, "null", `"2026-01-01T00:00:00Z"`, 1),
		"wrong discriminator": strings.Replace(raw, `"type":"packages"`, `"type":"private-marker"`, 1),
		"bad list":            strings.Replace(raw, `["jq","less"]`, `"private-marker"`, 1),
		"missing lists":       strings.Replace(raw, `"packages":{`, `"private-marker":{`, 1),
	} {
		if _, _, err := packageEnvironment(strings.NewReader(body)); err == nil || strings.Contains(err.Error(), "private-marker") {
			t.Errorf("%s: expected a safe rejection", name)
		}
	}
}

func TestPackageImageKeyCommand(t *testing.T) {
	base := "reg.example.org/base:linux@sha256:" + strings.Repeat("a", 64)
	env := `{"id":"env_0123456789abcdef01234567","type":"environment","archived_at":null,"config":{"type":"cloud","networking":{"type":"limited","allowed_hosts":["b.test","a.test"],"allow_package_managers":true,"allow_mcp_servers":true},"packages":{"go":["example.com/cli@v1.0.0"],"type":"packages","apt":["jq","less"]}}}`
	var out strings.Builder
	if err := packageImageKey(nil, base, strings.NewReader(env), &out); err != nil || out.String() != "5542bfcd9e5438e08e43137216889f363f7cff2f3585d1b0fc5aa7fa0e3aa386\n" {
		t.Fatalf("package-image-key: %q, %v", out.String(), err)
	}
	qualified := strings.Replace(env, `"apt":["jq","less"]`, `"apt":["git:arm64=1:2.39.0","ssh:amd64"],"gem":["http:5.2.0","git:~> 2.2"]`, 1)
	out.Reset()
	if err := packageImageKey(nil, base, strings.NewReader(qualified), &out); err != nil || out.String() != "2aae091a619e3707430c7e2a2d23c7482e87beaa81347620dfcfe322323f112c\n" {
		t.Fatalf("qualified package key: %q, %v", out.String(), err)
	}
	for name, tc := range map[string]struct {
		args       []string
		base, body string
	}{
		"arguments": {[]string{"private-marker"}, base, env},
		"unpinned":  {nil, "base:latest", env},
		"URL":       {nil, base, strings.Replace(env, "jq", "https://private-marker@example.com/pkg", 1)},
		"mixed URL": {nil, base, strings.Replace(qualified, "git:~> 2.2", "git+https://private-marker@example.com/repo", 1)},
		"gist":      {nil, base, strings.Replace(env, `"apt":["jq","less"]`, `"npm":["gist:0123456789abcdef0123456789abcdef"]`, 1)},
		"bad JSON":  {nil, base, "private-marker"},
	} {
		out.Reset()
		err := packageImageKey(tc.args, tc.base, strings.NewReader(tc.body), &out)
		if err == nil || out.Len() != 0 || strings.Contains(err.Error(), "private-marker") {
			t.Errorf("%s: want a refusal with no key or input echoed", name)
		}
	}
}
