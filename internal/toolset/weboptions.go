package toolset

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata"
)

const maxWebDomains = 64

// Match the recorded refusals first. Other malformed values keep the local error.
func webOptionError(obj map[string]json.RawMessage, index int, tool, key string, local error) error {
	schema := func(field, reason string) error {
		return &ConfigError{stage: configSchema, Path: fmt.Sprintf("tool_configs.%d.%s%s", index, tool, field), Reason: reason, msg: local.Error()}
	}
	switch key {
	case "max_content_tokens":
		var n int64
		if json.Unmarshal(obj[key], &n) != nil {
			return local
		}
		if n <= 0 {
			return schema("."+key, "must be greater than 0")
		}
		return nil
	case "user_location":
		if obj[key][0] != '{' {
			return local
		}
		return checkLocation(obj[key], fmt.Sprintf("configs[%d].user_location", index))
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
				return webDomainConflict(index, tool)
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
		return nil
	}
	return local
}

// ISO 3166-1 alpha-2. The provider accepts a subset of these codes.
const countryCodes = " AD AE AF AG AI AL AM AO AQ AR AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ " +
	"BL BM BN BO BQ BR BS BT BV BW BY BZ CA CC CD CF CG CH CI CK CL CM CN CO CR " +
	"CU CV CW CX CY CZ DE DJ DK DM DO DZ EC EE EG EH ER ES ET FI FJ FK FM FO FR " +
	"GA GB GD GE GF GG GH GI GL GM GN GP GQ GR GS GT GU GW GY HK HM HN HR HT HU " +
	"ID IE IL IM IN IO IQ IR IS IT JE JM JO JP KE KG KH KI KM KN KP KR KW KY KZ " +
	"LA LB LC LI LK LR LS LT LU LV LY MA MC MD ME MF MG MH MK ML MM MN MO MP MQ " +
	"MR MS MT MU MV MW MX MY MZ NA NC NE NF NG NI NL NO NP NR NU NZ OM PA PE PF " +
	"PG PH PK PL PM PN PR PS PT PW PY QA RE RO RS RU RW SA SB SC SD SE SG SH SI " +
	"SJ SK SL SM SN SO SR SS ST SV SX SY SZ TC TD TF TG TH TJ TK TL TM TN TO TR " +
	"TT TV TW TZ UA UG UM US UY UZ VA VC VE VG VI VN VU WF WS YE YT ZA ZM ZW "

func checkLocation(raw json.RawMessage, path string) error {
	fields, err := configObject(agentToolsetType, path, raw)
	if err != nil {
		return err
	}
	keys := []string{"type", "city", "region", "country", "timezone"}
	if err := rejectKeysOutside(agentToolsetType, fields, path, keys...); err != nil {
		return err
	}
	for _, key := range keys {
		v, set := present(fields[key])
		if !set && key != "type" {
			continue
		}
		var value string
		if !set || json.Unmarshal(v, &value) != nil {
			return fmt.Errorf("%s: %s.%s must be a string", agentToolsetType, path, key)
		}
		switch key {
		case "type":
			if value != "approximate" {
				return fmt.Errorf("%s: %s.type must be approximate", agentToolsetType, path)
			}
		case "country":
			if len(value) != 2 || !strings.Contains(countryCodes, " "+value+" ") {
				return fmt.Errorf("%s: %s.country must be an uppercase ISO 3166-1 code", agentToolsetType, path)
			}
		case "timezone":
			if value == "" || value == "Local" {
				return fmt.Errorf("%s: %s.timezone must be an IANA time zone", agentToolsetType, path)
			}
			if _, err := time.LoadLocation(value); err != nil {
				return fmt.Errorf("%s: %s.timezone must be an IANA time zone", agentToolsetType, path)
			}
		}
	}
	return nil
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

func webDomainConflict(index int, tool string) error {
	return &ConfigError{stage: configSchema, Path: fmt.Sprintf("tool_configs.%d.%s", index, tool),
		Reason: "Only one of allowed_domains or blocked_domains may be set.",
		msg:    fmt.Sprintf("%s: configs[%d] cannot combine allowed_domains and blocked_domains", agentToolsetType, index)}
}

// WebOptions applies to exactly one enabled web tool on one resolved agent.
type WebOptions struct {
	AllowedDomains, BlockedDomains []string
	MaxContentTokens               int64
	Country                        string
}

// WebPolicies returns the enabled web tools across the agent's toolsets.
// An agent can split enabled tools across distinct entries.
func WebPolicies(tools []json.RawMessage) (map[string]WebOptions, error) {
	out := map[string]WebOptions{}
	for _, raw := range tools {
		var h struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &h); err != nil {
			return nil, err
		}
		if h.Type != agentToolsetType {
			continue
		}
		rs, err := resolveToolset(raw)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			if !IsWebTool(r.def.name) {
				continue
			}
			if _, dupe := out[r.def.name]; dupe {
				return nil, fmt.Errorf("duplicate enabled web tool %q", r.def.name)
			}
			out[r.def.name] = r.web
		}
	}
	return out, nil
}
