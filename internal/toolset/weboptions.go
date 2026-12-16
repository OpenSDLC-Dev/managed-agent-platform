package toolset

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const maxWebDomains = 64

// Match the recorded refusals before falling back to the local unsupported
// option error. Valid non-null options still require runtime support (#481).
func webOptionError(obj map[string]json.RawMessage, index int, tool, key string, local error) error {
	schema := func(field, reason string) error {
		return &ConfigError{stage: configSchema, Path: fmt.Sprintf("tool_configs.%d.%s%s", index, tool, field), Reason: reason, msg: local.Error()}
	}
	switch key {
	case "max_content_tokens":
		var n int64
		if json.Unmarshal(obj[key], &n) == nil && n <= 0 {
			return schema("."+key, "must be greater than 0")
		}
	case "allowed_domains", "blocked_domains":
		names := domainList(obj[key])
		if names == nil {
			return local
		}
		if !names.More() {
			return &ConfigError{Path: fmt.Sprintf("configs[%d].%s", index, key), Reason: "Empty list of domains is ambiguous. Provide at least one domain or null.", msg: local.Error()}
		}
		if key == "allowed_domains" {
			if denied := domainList(obj["blocked_domains"]); denied != nil && denied.More() {
				return schema("", "Only one of allowed_domains or blocked_domains may be set.")
			}
		}
		for i := 0; names.More(); i++ {
			if i == maxWebDomains {
				return schema("."+key, fmt.Sprintf("must contain no more than %d item(s)", maxWebDomains))
			}
			var value *string
			if err := names.Decode(&value); err != nil || value == nil {
				return local
			}
			if why := domainEntryReason(tool, *value); why != "" {
				return &ConfigError{stage: configDomain, Path: fmt.Sprintf("configs.%d.%s.%d", index, key, i), Reason: why, msg: local.Error()}
			}
		}
	}
	return local
}

// A request can be much larger than 64 entries. Stop at the first
// excess entry instead of materializing the entire list.
func domainList(raw json.RawMessage) *json.Decoder {
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if _, err := d.Token(); err != nil {
		return nil
	}
	return d
}

var domainChars = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func domainEntryReason(tool, entry string) string {
	if strings.Contains(entry, "://") {
		return `entry includes a URL scheme; provide a plain hostname like "example.com"`
	}
	host, _, path := strings.Cut(entry, "/")
	if path && tool == "web_fetch" {
		return `entry contains a path; the web_fetch hostname matcher compares bare hostnames only, provide a plain hostname like "example.com"`
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || !domainChars.MatchString(host) {
		return `entry is not a plain hostname; the host component must be ASCII letters, digits, hyphens, underscores, and dots only (no scheme, port, userinfo, brackets, wildcards, whitespace, or leading/trailing dot; use the xn-- punycode form for internationalized names) — provide a plain hostname like "example.com"`
	}
	return ""
}
