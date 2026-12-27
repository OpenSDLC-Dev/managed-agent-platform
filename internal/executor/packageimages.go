package executor

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// PackageImages contains deployment-approved image references. An environment
// can select a matching entry but cannot supply an image or registry name.
type PackageImages struct {
	byKey map[string]string
}

// Both the base and the prepared image must be immutable. Preserve the
// operator's exact spelling for the sandbox providers' adoption checks.
func imageDigest(image string) string {
	ref, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return ""
	}
	canonical, ok := ref.(reference.Canonical)
	if !ok || canonical.Digest().Algorithm() != "sha256" {
		return ""
	}
	return canonical.Digest().String()
}

// ParsePackageImages reads comma-separated key=image pairs. Never include an
// invalid setting in diagnostics: a misplaced registry URL can contain auth.
func ParsePackageImages(base, raw string) (PackageImages, error) {
	if strings.TrimSpace(raw) == "" {
		return PackageImages{}, nil
	}
	baseDigest := imageDigest(base)
	if baseDigest == "" {
		return PackageImages{}, errors.New("EXECUTOR_PACKAGE_IMAGES requires EXECUTOR_IMAGE pinned by sha256 digest")
	}
	images := make(map[string]string)
	for i, binding := range strings.Split(raw, ",") {
		key, image, _ := strings.Cut(strings.TrimSpace(binding), "=")
		_, err := hex.DecodeString(key)
		if len(key) != 64 || key != strings.ToLower(key) || err != nil {
			return PackageImages{}, fmt.Errorf("EXECUTOR_PACKAGE_IMAGES entry %d: expected a lowercase package key", i+1)
		}
		if images[key] != "" {
			return PackageImages{}, fmt.Errorf("EXECUTOR_PACKAGE_IMAGES entry %d: duplicate package key", i+1)
		}
		if digest := imageDigest(image); digest == "" || digest == baseDigest {
			return PackageImages{}, fmt.Errorf("EXECUTOR_PACKAGE_IMAGES entry %d: expected a distinct prepared image pinned by sha256 digest", i+1)
		}
		images[key] = image
	}
	return PackageImages{byKey: images}, nil
}

// Recognize schemes at a token boundary, including after a VCS prefix.
// A package name such as metadata must not match the data: scheme.
var packageSource = regexp.MustCompile(`(?i)//|:/|(?:^|[^a-z0-9._-])(?:https?|file|data|ftp|ssh|git|gist|github|gitlab|bitbucket|sftp):|[^@\s]+@[^/\s:]+:`)

// npm registry aliases use name@npm:target. Either name may be scoped.
// Match the entire argument so the exception cannot hide a URL, path,
// second alias or Git source. npm treats tarball names as file specs.
const npmName = `(?:@[A-Za-z0-9][A-Za-z0-9._-]*/)?[A-Za-z0-9][A-Za-z0-9._-]*`

var (
	npmRegistryAlias = regexp.MustCompile(`^` + npmName + `@(?i:npm):` + npmName +
		`(?:@[A-Za-z0-9*^~<>=][A-Za-z0-9._*^~<>=+| \t-]*)?$`)
	npmTarball = regexp.MustCompile(`(?i)\.(?:tgz|tar(?:\.gz)?)(?:@|$)`)
)

// A package can share its name with a URI scheme. Only disambiguate a
// complete manager argument, never a substring of a source or credentials.
// Unknown architectures and unrecognized requirements keep the installer.
var (
	// npm resolves owner/repo and name@owner/repo through GitHub. A
	// scoped registry package such as @owner/name remains eligible.
	npmRepository  = regexp.MustCompile(`^(?:(?:@[^/@:\s]+/)?[^/@:\s]+@)?[^./@:#\s][^/@:#\s]*/[^/@:#\s]+(?:#.*)?$`)
	aptPackageArch = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+:` +
		`(?:all|any|native|amd64|arm64|armel|armhf|i386|loong64|mipsel|mips64el|ppc64el|riscv64|s390x)` +
		`(?:=(?:[0-9]+:)?[0-9][0-9A-Za-z.+~-]*)?$`)
	gemRequirement = regexp.MustCompile(`^[A-Za-z0-9._-]+:[ \t]*(?:=|!=|[<>]=?|~>)?[ \t]*` +
		`[0-9]+(?:\.[0-9A-Za-z]+)*(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?[ \t]*$`)
)

func hasPackageSource(manager, entry string) bool {
	if manager == "npm" && npmRepository.MatchString(strings.TrimSpace(entry)) {
		return true
	}
	if !packageSource.MatchString(entry) {
		return false
	}
	switch manager {
	case "npm":
		return !npmRegistryAlias.MatchString(entry) || npmTarball.MatchString(entry)
	case "apt":
		return !aptPackageArch.MatchString(entry)
	case "gem":
		return !gemRequirement.MatchString(entry)
	default:
		return true
	}
}

// imagePackages drops empty manager lists. Preserve each manager's argument
// order, including repeats. URL-based installs keep the normal credential path.
func imagePackages(src map[string][]string) (map[string][]string, bool) {
	lists := make(map[string][]string)
	for name, entries := range src {
		if !slices.ContainsFunc(packageManagers, func(m packageManager) bool { return m.name == name }) || !validPackageList(entries) {
			return nil, false
		}
		for _, entry := range entries {
			if strings.ContainsRune(entry, 0) || hasPackageSource(name, entry) {
				return nil, false
			}
		}
		if len(entries) > 0 {
			lists[name] = entries
		}
	}
	return lists, len(lists) > 0
}

// PackageImageKey binds an operator's image to the exact environment and
// session policy. Hosts form a set. Package arguments are ordered lists.
func PackageImageKey(base string, id domain.ID, cfg domain.EnvironmentConfig) (string, error) {
	digest := imageDigest(base)
	if digest == "" {
		return "", errors.New("pin EXECUTOR_IMAGE by sha256 digest")
	}
	net := cfg.Networking
	if cfg.Type != domain.EnvCloud || !domain.WellFormedID(id.String(), domain.PrefixEnvironment) ||
		(net.Type != domain.NetLimited && net.Type != domain.NetUnrestricted) {
		return "", errors.New("expected a Cloud environment with a network policy")
	}
	packages, ok := imagePackages(cfg.Packages)
	if !ok {
		return "", errors.New("expected nonempty package lists without URLs or invalid arguments")
	}
	net.AllowedHosts = slices.Clone(net.AllowedHosts)
	slices.Sort(net.AllowedHosts)
	net.AllowedHosts = slices.Compact(net.AllowedHosts)
	// Version the encoding independently of the public environment response.
	body, err := json.Marshal(struct {
		Version     int
		Environment domain.ID
		Base        string
		Network     domain.Networking
		Packages    map[string][]string
	}{1, id, digest, net, packages})
	if err != nil {
		return "", errors.New("cannot encode package image key")
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

type packageSelection struct {
	baseDigest  string
	key         string
	previousKey string
}

// Called under the sandbox lock. Only the current mapping can select a new
// image. The previous binding permits adoption by instance ID after a change.
func (e *Executor) selectPackageImage(ctx context.Context, conn *pgxpool.Conn, sess sessionRun, spec *sandbox.Spec) (packageSelection, error) {
	p := packageSelection{baseDigest: imageDigest(spec.Image)}
	if p.baseDigest == "" {
		return p, nil
	}
	ws, sid := workspace.ID(ctx), spec.SessionID.String()
	rows, err := conn.Query(ctx, `SELECT instance_id, image, COALESCE(package_key,''), '' AS intent_id
		FROM session_package_images WHERE workspace_id=$1 AND session_id=$2 AND base_digest=$3
		UNION ALL
		SELECT '', image, '', intent_id FROM session_package_image_intents
		WHERE workspace_id=$1 AND session_id=$2 AND base_digest=$3`, ws, sid, p.baseDigest)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var prior sandbox.InstanceImage
		var key, intent string
		if err := rows.Scan(&prior.InstanceID, &prior.Image, &key, &intent); err != nil {
			return p, err
		}
		if intent == "" {
			spec.PreviousPackageImage, p.previousKey = prior, key
		} else {
			if spec.PendingPackageImages == nil {
				spec.PendingPackageImages = make(map[string]string)
			}
			spec.PendingPackageImages[intent] = prior.Image
		}
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	if len(e.cfg.PackageImages.byKey) == 0 && spec.PreviousPackageImage.InstanceID == "" && len(spec.PendingPackageImages) == 0 {
		return p, nil
	}
	// Harvest clears the install list. The environment still identifies
	// which image to use if the checkpoint needs a fresh sandbox.
	p.key, err = PackageImageKey(spec.Image, sess.envID, sess.envConfig)
	if err != nil {
		return p, nil
	}
	image := e.cfg.PackageImages.byKey[p.key]
	if image != "" {
		spec.PackageImage = image
		// Both providers call this only after checking for an existing
		// instance. Reuse a pending selection when a create reply was lost.
		spec.StartPackageImage = func(ctx context.Context) (string, error) {
			var intent string
			err := conn.QueryRow(ctx, `INSERT INTO session_package_image_intents
				(workspace_id,session_id,intent_id,base_digest,image,package_key)
				VALUES ($1,$2,$3,$4,$5,$6)
				ON CONFLICT (workspace_id,session_id,package_key,image)
				DO UPDATE SET image=excluded.image RETURNING intent_id`,
				ws, sid, rand.Text(), p.baseDigest, image, p.key).Scan(&intent)
			return intent, err
		}
	}
	return p, nil
}

// A hit is established by the provider's actual image. Either backend can
// fall back to the base image, including after an image pull failure.
func (p packageSelection) bind(ctx context.Context, conn *pgxpool.Conn, spec sandbox.Spec, sb sandbox.Sandbox) (bool, error) {
	if spec.PackageImage == "" && spec.PreviousPackageImage.InstanceID == "" && len(spec.PendingPackageImages) == 0 {
		return false, nil
	}
	ws, sid := workspace.ID(ctx), spec.SessionID.String()
	actual, id := sb.Image(), sb.InstanceID()
	if actual == "" || id == "" {
		return false, sandbox.ErrSpecMismatch
	}
	if actual == spec.Image {
		// A confirmed base-image fallback cannot claim a prepared layer.
		if len(spec.PendingPackageImages) != 0 || spec.PackageImage != "" {
			_, err := conn.Exec(ctx, `DELETE FROM session_package_image_intents
				WHERE workspace_id=$1 AND session_id=$2`, ws, sid)
			return false, err
		}
		return false, nil
	}
	if spec.PreviousPackageImage.InstanceID == id {
		if spec.PreviousPackageImage.Image != actual {
			return false, sandbox.ErrSpecMismatch
		}
		if p.previousKey == "" {
			return false, nil
		}
		if p.previousKey == p.key {
			return true, nil
		}
		// Invalidate before the first ordinary install. Changing A to B
		// and back to A cannot restore the original image's package state.
		tag, err := conn.Exec(ctx, `UPDATE session_package_images SET package_key=NULL
			WHERE workspace_id=$1 AND session_id=$2 AND instance_id=$3`, ws, sid, id)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() != 1 {
			return false, errors.New("package image binding changed during setup")
		}
		return false, nil
	}
	prepared, ok := sb.(sandbox.PreparedInstance)
	if !ok || prepared.PackageImageIntent() == "" {
		return false, sandbox.ErrSpecMismatch
	}
	// The observed label and image must identify the same durable create.
	// Consume all outstanding selections atomically with pinning the winner
	// by instance ID. A failed write leaves the original selection usable.
	var hit bool
	err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO session_package_images
			(workspace_id,session_id,instance_id,base_digest,image,package_key)
			SELECT workspace_id,session_id,$3,base_digest,image,
				CASE WHEN package_key=$7 THEN package_key END
			FROM session_package_image_intents
			WHERE workspace_id=$1 AND session_id=$2 AND base_digest=$4 AND image=$5 AND intent_id=$6
			ON CONFLICT (workspace_id,session_id) DO UPDATE SET
			instance_id=excluded.instance_id,base_digest=excluded.base_digest,
			image=excluded.image,package_key=excluded.package_key
			RETURNING package_key IS NOT NULL`,
			ws, sid, id, p.baseDigest, actual, prepared.PackageImageIntent(), p.key).Scan(&hit)
		if errors.Is(err, pgx.ErrNoRows) {
			return sandbox.ErrSpecMismatch
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM session_package_image_intents
			WHERE workspace_id=$1 AND session_id=$2`, ws, sid)
		return err
	})
	return hit && err == nil, err
}
