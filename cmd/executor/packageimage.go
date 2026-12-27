package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/go-jose/go-jose/v4/json"
	"golang.org/x/text/encoding"
	"golang.org/x/text/transform"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/executor"
)

// packageEnvironment accepts the API's GET environment response. Ignore
// resource metadata and remove the output-only packages discriminator.
// Reject duplicate keys instead of combining lists from different objects.
func packageEnvironment(in io.Reader) (domain.ID, domain.EnvironmentConfig, error) {
	var env struct {
		ID   domain.ID `json:"id"`
		Type string    `json:"type"`
		// The Go SDK decodes an active environment's null into an empty
		// string. Archive timestamps stay nonempty on both paths.
		ArchivedAt string `json:"archived_at"`
		Config     struct {
			Type       domain.EnvironmentKind     `json:"type"`
			Networking domain.Networking          `json:"networking"`
			Packages   map[string]json.RawMessage `json:"packages"`
		} `json:"config"`
	}
	// Match the API's UTF-8 check before JSON can replace invalid bytes in a package name.
	dec := json.NewDecoder(transform.NewReader(in, encoding.UTF8Validator))
	cfg := domain.EnvironmentConfig{}
	if dec.Decode(&env) != nil || dec.Decode(new(json.RawMessage)) != io.EOF ||
		!domain.WellFormedID(env.ID.String(), domain.PrefixEnvironment) || env.Type != "environment" ||
		env.ArchivedAt != "" || env.Config.Type != domain.EnvCloud || env.Config.Packages == nil ||
		(env.Config.Networking.Type != domain.NetLimited && env.Config.Networking.Type != domain.NetUnrestricted) {
		return "", cfg, errors.New("expected one active Cloud environment response on stdin")
	}
	packages := make(map[string][]string)
	for name, raw := range env.Config.Packages {
		if name == "type" {
			var kind string
			if json.Unmarshal(raw, &kind) != nil || kind != "packages" {
				return "", cfg, errors.New("invalid environment package type")
			}
			continue
		}
		var list []string
		if json.Unmarshal(raw, &list) != nil || list == nil {
			return "", cfg, errors.New("expected package lists in the environment")
		}
		packages[name] = list
	}
	cfg.Type, cfg.Networking, cfg.Packages = env.Config.Type, env.Config.Networking, packages
	return env.ID, cfg, nil
}

func packageImageKey(args []string, base string, in io.Reader, out io.Writer) error {
	if len(args) != 0 {
		return errors.New("usage: executor package-image-key < environment.json")
	}
	id, cfg, err := packageEnvironment(in)
	if err != nil {
		return err
	}
	key, err := executor.PackageImageKey(base, id, cfg)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, key)
	return err
}
