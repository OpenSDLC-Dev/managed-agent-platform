package executor

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

var (
	packageBaseImage = "base.example.com/os/sandbox:stable@sha256:" + strings.Repeat("a", 64)
	preparedImage    = "registry.example.org:5000/project/prepared@sha256:" + strings.Repeat("b", 64)
)

func TestPackageImageConfiguration(t *testing.T) {
	if empty, err := ParsePackageImages("debian:stable-slim", ""); err != nil || len(empty.byKey) != 0 {
		t.Fatalf("empty configuration = %v, %v", empty, err)
	}
	k := strings.Repeat("c", 64)
	second := strings.Repeat("d", 64)
	other := "other@sha256:" + strings.Repeat("e", 64)
	selected, err := ParsePackageImages(packageBaseImage, k+"="+preparedImage+", "+second+"="+other)
	if err != nil || len(selected.byKey) != 2 || selected.byKey[k] != preparedImage || selected.byKey[second] != other {
		t.Fatalf("configuration = %v, %v", selected, err)
	}
	for name, raw := range map[string]string{
		"missing image":          k,
		"tag only":               k + "=acme/image:stable",
		"bare digest":            k + "=sha256:" + strings.Repeat("a", 64),
		"bad digest":             k + "=acme/image@sha256:0",
		"wrong digest algorithm": k + "=acme/image@sha512:" + strings.Repeat("f", 128),
		"same base":              k + "=copy@" + imageDigest(packageBaseImage),
		"credential":             k + "=https://user:secret@example.com/demo@sha256:" + strings.Repeat("9", 64),
		"duplicate":              k + "=" + preparedImage + "," + k + "=" + other,
		"missing key":            "=" + preparedImage,
		"invalid key":            strings.Repeat("z", 64) + "=" + preparedImage,
		"mixed case":             strings.ToUpper(k) + "=" + preparedImage,
		"blank binding":          k + "=" + preparedImage + ",",
	} {
		t.Run(name, func(t *testing.T) {
			if partial, err := ParsePackageImages(packageBaseImage, raw); err == nil || strings.Contains(err.Error(), "secret") || len(partial.byKey) != 0 {
				t.Error("accepted an invalid mapping or disclosed the setting")
			}
		})
	}
	for _, base := range []string{"", "sandbox:latest", "user:secret@registry.example.org/invalid"} {
		if _, err := ParsePackageImages(base, k+"="+preparedImage); err == nil || strings.Contains(err.Error(), "secret") {
			t.Error("accepted mutable or invalid base image or disclosed the setting")
		}
	}
}

func TestPackageSetupBoundToClaim(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	h.setNetworking(t, domain.Networking{Type: domain.NetLimited, AllowPackageManagers: true})
	h.setPackages(t, map[string][]string{"apt": {"less"}})
	h.suspend(t, `{"name":"bash","input":{"command":"true"}}`)
	// Packages stay live after enqueue. The session retains its network policy.
	h.setPackages(t, map[string][]string{"apt": {"jq"}})
	item, err := h.queue.Claim(t.Context(), queue.ToolExec, time.Minute)
	if err != nil || item == nil {
		t.Fatalf("claim: %v", err)
	}
	otherEnv, otherWorkspace := *item, *item
	_, otherEnv.EnvironmentID = pgtest.NewSession(t, h.pool, "cloud")
	otherWorkspace.WorkspaceID = "another-workspace"
	for _, wrong := range []*queue.Item{&otherEnv, &otherWorkspace} {
		if _, live, err := h.exec.sessionForRun(t.Context(), wrong); err != nil || live {
			t.Errorf("mismatched package configuration accepted: %v, %v", live, err)
		}
	}
	sess, live, err := h.exec.sessionForRun(t.Context(), item)
	if err != nil || !live || sess.envID != h.envID || len(sess.packages["apt"]) != 1 || sess.packages["apt"][0] != "jq" {
		t.Fatalf("claim lost packages: %v, %v", live, err)
	}
	if sess.envConfig.Networking.Type != domain.NetLimited || !sess.envConfig.Networking.AllowPackageManagers {
		t.Fatal("claim lost the session network policy")
	}
}

func TestImagePackages(t *testing.T) {
	all := map[string][]string{
		"apt":   {"jq:amd64", "less", "jq:amd64", "git:arm64", "libmetadata:amd64", "ssh:amd64", "gist:arm64", "git:arm64=1:2.39.0", "http:arm64=2:3.4-1"},
		"cargo": {"ripgrep"},
		"gem":   {"rails:7.0", "git:2.2.0", "gist:1.0", "metadata:1.0.0", "http:5.2.0", "git:~> 2.2", "ssh:>=1.2.0-beta"},
		"go":    {"example.org/cli@latest"},
		"npm":   {"@example/pkg@1.0.0"},
		"pip":   {"requests==2.32.0"},
	}
	if got, ok := imagePackages(all); !ok || !reflect.DeepEqual(got, all) {
		t.Fatal("did not preserve manager names and argument order")
	}
	if got, ok := imagePackages(map[string][]string{"apt": all["apt"], "pip": {}, "go": nil}); !ok || !reflect.DeepEqual(got, map[string][]string{"apt": all["apt"]}) {
		t.Fatal("non-canonical empty lists")
	}
	for name, pkgs := range map[string]map[string][]string{
		"empty":             {"apt": {}},
		"unknown manager":   {"unknown": {"pkg"}},
		"missing argument":  {"apt": {"jq", ""}},
		"option":            {"go": {"-x"}},
		"nul":               {"go": {"a\x00b"}},
		"inline":            {"npm": {"pkg@https://example.org/pkg.tgz"}},
		"direct":            {"pip": {"pkg @ git+https://example.org/x"}},
		"file":              {"pip": {"lib @ file:relative"}},
		"protocol relative": {"npm": {"//example.org/pkg"}},
		"ssh":               {"npm": {"git@example.org:pkg"}},
		"opaque":            {"npm": {"pkg@DATA:application/gzip;base64,AA=="}},
		"repository":        {"npm": {"lib@github:org/repo"}},
		"gist":              {"npm": {"gist:0123456789abcdef0123456789abcdef"}},
		"github shorthand":  {"npm": {"owner/repo"}},
		"named shorthand":   {"npm": {"lib@owner/repo"}},
		"scoped shorthand":  {"npm": {"@owner/lib@org/repo#tag"}},
		"named gist":        {"npm": {"lib@gist:0123456789abcdef0123456789abcdef"}},
		"git source":        {"npm": {"git:arm64"}},
		"qualified URL":     {"gem": {"git://example.org/repo"}},
		"nested scheme":     {"pip": {"lib @ git+ssh:user@example.org:repo"}},
		"file source":       {"apt": {"file:relative"}},
		"gem file source":   {"gem": {"file:relative"}},
		"gem opaque source": {"gem": {"git:refs/main"}},
		"gem URL":           {"gem": {"http:5.2.0", "http://example.org/archive.gem"}},
		"apt URL":           {"apt": {"ssh:amd64", "git:arm64=1:https://example.org/pkg"}},
		"apt ssh source":    {"apt": {"ssh:repo.example.org"}},
		"npm gem syntax":    {"npm": {"http:5.2.0"}},
		"npm apt syntax":    {"npm": {"git:arm64=1:2.39.0"}},
		"credentials":       {"pip": {"https://example:fixture@example.org/pkg"}},
		"combined":          {"apt": {"jq"}, "pip": {"https://example.org/pkg"}},
	} {
		if _, ok := imagePackages(pkgs); ok {
			t.Errorf("unexpected eligible manifest: %s", name)
		}
	}
}

func TestPackageImageNPMAliases(t *testing.T) {
	aliases := []string{
		"alias@npm:target@^1.0", "@scope/pkg@npm:other@latest",
		"@owner/registry@npm:@other/alias@*", "foo@npm:@scope/pkg",
		"alias.v2@npm:target@>=1 <2", "lib@NPM:other@1.0.0-rc.1+build",
	}
	if got, ok := imagePackages(map[string][]string{"npm": aliases}); !ok || !reflect.DeepEqual(got["npm"], aliases) {
		t.Error("registry aliases must keep their names, selectors and order")
	}
	for _, other := range []string{
		"alias@npm:owner/repo", "alias@npm:owner/repo#main", "alias@npm:gist:abc",
		"alias@npm:git@example.org:repo", "@org/lib@npm:git+ssh://example.org/pkg",
		"alias@npm:target@https://example.org/pkg.tgz", "alias@npm:target@owner/repo",
		"alias@npm:file:relative", "alias@npm:../target", "alias@npm:archive.tgz",
		"alias@npm:target@bundle.tar.gz", "bundle.tar@npm:target",
		"alias@npm:nested@npm:target", "alias@npm:target#main", "alias@npm:target?key=value",
		"person@example.org:repo", "https://user@npm:secret@example.org/pkg",
	} {
		if _, ok := imagePackages(map[string][]string{"npm": {aliases[0], other}}); ok {
			t.Errorf("unexpected alias eligibility for %q", other)
		}
	}
	if _, ok := imagePackages(map[string][]string{"pip": {aliases[0]}}); ok {
		t.Fatal("alias syntax must be specific to npm")
	}
}

func TestPackageImageKey(t *testing.T) {
	id := domain.NewID(domain.PrefixEnvironment)
	cfg := domain.EnvironmentConfig{
		Type: domain.EnvCloud, Networking: domain.Networking{
			Type: domain.NetLimited, AllowedHosts: []string{"b.test", "a.test", "b.test"},
			AllowPackageManagers: true, AllowMCPServers: true,
		}, Packages: map[string][]string{"apt": {"jq", "less", "jq"}, "go": {}},
	}
	key, err := PackageImageKey(packageBaseImage, id, cfg)
	if err != nil || len(key) != 64 || cfg.Networking.AllowedHosts[0] != "b.test" {
		t.Fatalf("key generation changed the policy or failed: %v", err)
	}
	cfg.Networking.AllowedHosts = []string{"a.test", "b.test"}
	delete(cfg.Packages, "go")
	if got, err := PackageImageKey("alias.example.org/base@"+imageDigest(packageBaseImage), id, cfg); err != nil || got != key {
		t.Fatal("host order, an empty list or another name for the base changed the key")
	}
	for name, change := range map[string]func(*domain.EnvironmentConfig){
		"hosts":          func(c *domain.EnvironmentConfig) { c.Networking.AllowedHosts = []string{"c.test"} },
		"mcp":            func(c *domain.EnvironmentConfig) { c.Networking.AllowMCPServers = false },
		"package policy": func(c *domain.EnvironmentConfig) { c.Networking.AllowPackageManagers = false },
		"topology":       func(c *domain.EnvironmentConfig) { c.Networking = domain.Networking{Type: domain.NetUnrestricted} },
		"order":          func(c *domain.EnvironmentConfig) { c.Packages = map[string][]string{"apt": {"jq", "jq", "less"}} },
		"repeat":         func(c *domain.EnvironmentConfig) { c.Packages = map[string][]string{"apt": {"jq", "less"}} },
		"manager":        func(c *domain.EnvironmentConfig) { c.Packages = map[string][]string{"npm": c.Packages["apt"]} },
	} {
		changed := cfg
		change(&changed)
		if got, err := PackageImageKey(packageBaseImage, id, changed); err != nil || got == key {
			t.Errorf("%s missing from key: %v", name, err)
		}
	}
	if got, err := PackageImageKey(packageBaseImage, domain.NewID(domain.PrefixEnvironment), cfg); err != nil || got == key {
		t.Error("shared key across environments")
	}
	if got, err := PackageImageKey(preparedImage, id, cfg); err != nil || got == key {
		t.Error("shared key across base digests")
	}
	cfg.Type = domain.EnvSelfHosted
	if got, err := PackageImageKey(packageBaseImage, id, cfg); err == nil || got != "" {
		t.Error("accepted a self-hosted environment")
	}
}

type packageImageSandbox struct {
	*fakeSandbox
	image  string
	intent string
}

func (s *packageImageSandbox) PackageImageIntent() string { return s.intent }
func (s *packageImageSandbox) Image() string              { return s.image }

func packageImageHarness(t *testing.T) (*harness, *packageImageSandbox) {
	t.Helper()
	return packageImageHarnessWith(t, map[string][]string{"apt": {"jq"}})
}

func packageImageHarnessWith(t *testing.T, packages map[string][]string) (*harness, *packageImageSandbox) {
	t.Helper()
	sb := &packageImageSandbox{fakeSandbox: &fakeSandbox{instance: "first"}}
	h := newHarness(t, sb.fakeSandbox)
	network := domain.Networking{Type: domain.NetLimited, AllowPackageManagers: true}
	h.setNetworking(t, network)
	h.setPackages(t, packages)
	h.exec.cfg.Image = packageBaseImage
	key, err := PackageImageKey(packageBaseImage, h.envID, domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: network, Packages: packages})
	if err != nil {
		t.Fatal(err)
	}
	h.exec.cfg.PackageImages, err = ParsePackageImages(packageBaseImage, key+"="+preparedImage)
	if err != nil {
		t.Fatal(err)
	}
	h.prov.provisionHook = func(spec sandbox.Spec) (sandbox.Sandbox, error) {
		if sb.image == "" {
			labels := map[string]string{}
			if err := spec.LabelPackageImage(t.Context(), labels); err != nil {
				return nil, err
			}
			sb.intent = labels[sandbox.PackageImageLabel]
			sb.image = spec.CreationImage()
		} else if !spec.CanAdoptImage(sb.image, sb.InstanceID(), sb.intent) {
			return nil, sandbox.ErrSpecMismatch
		}
		return sb, nil
	}
	return h, sb
}

func TestPackageImageQualifiedPackages(t *testing.T) {
	h, sb := packageImageHarnessWith(t, map[string][]string{
		"apt": {"git:arm64=1:2.39.0", "ssh:amd64"},
		"gem": {"http:5.2.0", "git:~> 2.2"},
		"npm": {"@scope/pkg@npm:other@latest", "foo@npm:@scope/pkg"},
	})
	h.suspend(t, writeUse("first.txt", "saved"))
	h.stepOnce(t)
	if sb.image != preparedImage || probes(sb.fakeSandbox) != 0 || len(installCmds(sb.fakeSandbox)) != 0 || sb.files["/workspace/first.txt"] != "saved" {
		t.Fatal("qualified packages must use the matching image without running the installer")
	}
}

func TestPackageImageAdoption(t *testing.T) {
	h, sb := packageImageHarness(t)
	run := func(path string) {
		t.Helper()
		h.suspend(t, writeUse(path, "saved"))
		h.stepOnce(t)
	}
	run("first.txt")
	if sb.image != preparedImage || probes(sb.fakeSandbox) != 0 || len(installCmds(sb.fakeSandbox)) != 0 {
		t.Fatalf("did not start from the prepared image: %q", sb.image)
	}
	// A second executor has no in-process state and no longer lists the image.
	h.exec = New(h.pool, h.log, h.queue, h.prov, h.blobs, h.cipher, Config{Image: packageBaseImage})
	run("second.txt")
	spec := h.prov.lastSpec
	if spec.CreationImage() != packageBaseImage || spec.AcceptsImage(preparedImage, "replacement") ||
		!spec.AcceptsImage(preparedImage, sb.InstanceID()) || len(installCmds(sb.fakeSandbox)) != 0 {
		t.Fatal("retiring a mapping must preserve exactly the previous layer")
	}
	h.setPackages(t, map[string][]string{"apt": {"less"}})
	run("third.txt")
	h.setPackages(t, map[string][]string{"apt": {"jq"}})
	run("fourth.txt")
	run("fifth.txt")
	cmds := installCmds(sb.fakeSandbox)
	if len(cmds) != 2 || !strings.Contains(cmds[0], "less") || !strings.Contains(cmds[1], "jq") {
		t.Fatalf("changing back to the original list must install it once: %q", cmds)
	}
	if len(h.prov.reapedSnapshot()) != 0 || sb.files["/workspace/first.txt"] != "saved" || sb.files["/workspace/fifth.txt"] != "saved" {
		t.Fatal("a package change lost the workspace")
	}
}

func TestPackageImageMiss(t *testing.T) {
	for _, name := range []string{"base fallback", "policy", "removed", "URL"} {
		t.Run(name, func(t *testing.T) {
			h, sb := packageImageHarness(t)
			want := ""
			switch name {
			case "base fallback":
				want = preparedImage
				sb.image = packageBaseImage
			case "policy":
				h.setNetworking(t, domain.Networking{Type: domain.NetUnrestricted})
			case "removed":
				h.exec.cfg.PackageImages = PackageImages{}
			case "URL":
				h.setPackages(t, map[string][]string{"pip": {"https://packages.example.org/package.tgz"}})
			}
			h.suspend(t, writeUse("miss.txt", "ok"))
			h.stepOnce(t)
			if sb.image != packageBaseImage || h.prov.lastSpec.PackageImage != want || len(installCmds(sb.fakeSandbox)) != 1 {
				t.Fatalf("image=%q requested=%q installs=%d", sb.image, h.prov.lastSpec.PackageImage, len(installCmds(sb.fakeSandbox)))
			}
		})
	}
}

func TestPackageImageCheckpointUsesCurrentMapping(t *testing.T) {
	next := "registry.example.org/rebuild@sha256:" + strings.Repeat("c", 64)
	for _, tc := range []struct {
		name, want string
		installs   int
	}{
		{"withdrawn", packageBaseImage, 1},
		{"replaced", next, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, sb := packageImageHarness(t)
			h.suspend(t, writeUse("before.txt", "prior"))
			h.stepOnce(t)
			if sb.image != preparedImage || sb.files["/workspace/before.txt"] != "prior" {
				t.Fatal("missing initial prepared sandbox")
			}
			key := checkpointBlob(t, h, map[string]string{"workspace/before.txt": "prior"})
			setMarker(t, h, "ready", key)
			sb.image, sb.instance, sb.files = "", "second", nil
			for k := range h.exec.cfg.PackageImages.byKey {
				if tc.want == packageBaseImage {
					delete(h.exec.cfg.PackageImages.byKey, k)
				} else {
					h.exec.cfg.PackageImages.byKey[k] = next
				}
			}
			h.suspend(t, writeUse("after.txt", "new"))
			h.stepOnce(t)
			if sb.image != tc.want || len(installCmds(sb.fakeSandbox)) != tc.installs || sb.files["/workspace/after.txt"] != "new" {
				t.Fatalf("restore image=%q installs=%d post-restore file=%q", sb.image, len(installCmds(sb.fakeSandbox)), sb.files["/workspace/after.txt"])
			}
			if state, got := markerState(t, h); state != "consumed" || got != key {
				t.Fatalf("checkpoint = %s, %s", state, got)
			}
			if path, _ := sb.restoreArchive(); path == "" {
				t.Fatal("checkpoint never reached the replacement")
			}
		})
	}
}

func TestPackageImageHarvest(t *testing.T) {
	h, sb := packageImageHarness(t)
	h.seedOutcome(t, domain.OutcomeResultEvaluating)
	h.enqueueHarvest(t)
	h.stepOnce(t)
	if sb.image != preparedImage || probes(sb.fakeSandbox) != 0 || len(installCmds(sb.fakeSandbox)) != 0 {
		t.Fatal("harvest lost its environment or ran the installer")
	}
}

func provisionPackageImage(t *testing.T, h *harness, pkg string) error {
	t.Helper()
	cfg := domain.EnvironmentConfig{
		Type:       domain.EnvCloud,
		Networking: domain.Networking{Type: domain.NetLimited, AllowPackageManagers: true},
		Packages:   map[string][]string{"apt": {pkg}},
	}
	_, err := h.exec.provisionSandbox(fixtureWorkspace(t.Context()), h.sid, sessionRun{
		envID: h.envID, envConfig: cfg, networking: cfg.Networking, packages: cfg.Packages,
	}, func() {})
	return err
}

func TestPackageImageInterruptedBinding(t *testing.T) {
	for _, fault := range []string{"lost reply", "failed binding"} {
		for _, change := range []string{"withdraw", "replace", "packages"} {
			t.Run(fault+"/"+change, func(t *testing.T) {
				h, sb := packageImageHarness(t)
				create := h.prov.provisionHook
				if fault == "lost reply" {
					h.prov.provisionHook = func(spec sandbox.Spec) (sandbox.Sandbox, error) {
						if _, err := create(spec); err != nil {
							return nil, err
						}
						return nil, context.Canceled
					}
				} else if _, err := h.pool.Exec(t.Context(), `ALTER TABLE session_package_images ADD CONSTRAINT test_no_bind CHECK(instance_id IS NULL)`); err != nil {
					t.Fatal(err)
				}
				err := provisionPackageImage(t, h, "jq")
				if err == nil || sb.image != preparedImage || len(installCmds(sb.fakeSandbox)) != 0 {
					t.Fatalf("expected interruption after create, image=%q err=%v", sb.image, err)
				}
				if fault == "lost reply" {
					if !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
					h.prov.provisionHook = create
				} else if _, err := h.pool.Exec(t.Context(), `ALTER TABLE session_package_images DROP CONSTRAINT test_no_bind`); err != nil {
					t.Fatal(err)
				}
				mappings := PackageImages{}
				pkg := "jq"
				switch change {
				case "replace":
					mappings = h.exec.cfg.PackageImages
					for key := range mappings.byKey {
						mappings.byKey[key] = "registry.example.org/rebuild@sha256:" + strings.Repeat("c", 64)
					}
				case "packages":
					pkg = "less"
				}
				h.exec = New(h.pool, h.log, h.queue, h.prov, h.blobs, h.cipher, Config{Image: packageBaseImage, PackageImages: mappings})
				if err := provisionPackageImage(t, h, pkg); err != nil {
					t.Fatal(err)
				}
				if err := provisionPackageImage(t, h, "jq"); err != nil {
					t.Fatal(err)
				}
				cmds := installCmds(sb.fakeSandbox)
				if change == "packages" {
					if len(cmds) != 2 || !strings.Contains(cmds[0], "less") || !strings.Contains(cmds[1], "jq") {
						t.Fatalf("expected both installs: %q", cmds)
					}
				} else if len(cmds) != 0 {
					t.Fatalf("reinstalled after restart: %q", cmds)
				}
				h.exec.cfg.PackageImages = PackageImages{}
				sb.instance = "replacement"
				if err := provisionPackageImage(t, h, "jq"); !errors.Is(err, sandbox.ErrSpecMismatch) {
					t.Fatalf("retired image accepted on another instance: %v", err)
				}
			})
		}
	}
}

func TestPackageImageIntent(t *testing.T) {
	t.Run("selection failure precedes creation", func(t *testing.T) {
		h, sb := packageImageHarness(t)
		if _, err := h.pool.Exec(t.Context(), `ALTER TABLE session_package_image_intents ADD CONSTRAINT test_no_intent CHECK(false)`); err != nil {
			t.Fatal(err)
		}
		if err := provisionPackageImage(t, h, "jq"); err == nil || !strings.Contains(err.Error(), "test_no_intent") || sb.image != "" {
			t.Fatalf("created without durable selection: %q %v", sb.image, err)
		}
	})
	t.Run("intent cannot select a new layer", func(t *testing.T) {
		h, sb := packageImageHarness(t)
		create := h.prov.provisionHook
		h.prov.provisionHook = func(spec sandbox.Spec) (sandbox.Sandbox, error) {
			if err := spec.LabelPackageImage(t.Context(), map[string]string{}); err != nil {
				return nil, err
			}
			return nil, context.Canceled
		}
		if err := provisionPackageImage(t, h, "jq"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		h.exec.cfg.PackageImages = PackageImages{}
		h.prov.provisionHook = create
		if err := provisionPackageImage(t, h, "jq"); err != nil || sb.image != packageBaseImage || len(installCmds(sb.fakeSandbox)) != 1 {
			t.Fatalf("expected ordinary installation: %q %v", sb.image, err)
		}
		assertNoPackageIntents(t, h)
	})
	t.Run("label and image must agree", func(t *testing.T) {
		h, sb := packageImageHarness(t)
		create := h.prov.provisionHook
		h.prov.provisionHook = func(spec sandbox.Spec) (sandbox.Sandbox, error) {
			if _, err := create(spec); err != nil {
				return nil, err
			}
			return nil, context.Canceled
		}
		if err := provisionPackageImage(t, h, "jq"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		h.prov.provisionHook = create
		label := sb.intent
		sb.intent = "unrecognized"
		if err := provisionPackageImage(t, h, "jq"); !errors.Is(err, sandbox.ErrSpecMismatch) {
			t.Fatalf("wrong label: %v", err)
		}
		sb.intent = label
		h.exec.cfg.PackageImages = PackageImages{}
		sb.image = "different"
		if err := provisionPackageImage(t, h, "jq"); !errors.Is(err, sandbox.ErrSpecMismatch) {
			t.Fatalf("wrong image: %v", err)
		}
		sb.image = preparedImage
		if err := provisionPackageImage(t, h, "jq"); err != nil {
			t.Fatal(err)
		}
		assertNoPackageIntents(t, h)
	})
}

func assertNoPackageIntents(t *testing.T, h *harness) {
	t.Helper()
	var pending int
	if err := h.pool.QueryRow(t.Context(), `SELECT count(*) FROM session_package_image_intents WHERE session_id=$1`, h.sid.String()).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("outstanding package image selections: %d, %v", pending, err)
	}
}
