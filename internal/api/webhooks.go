package api

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/webhook"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

const (
	consoleWebhooksPath = consoleProxyRootPath + "/webhooks"
	consoleWebhookPath  = consoleWebhooksPath + "/{id}"
	webhookColumns      = `id,name,description,url,state,disabled_reason,created_at,updated_at`
)

type webhookTime struct{ time.Time }

func (t webhookTime) MarshalJSON() ([]byte, error) {
	return json.Marshal(t.UTC().Format("2006-01-02T15:04:05.000000Z"))
}

type webhookEndpoint struct {
	ID             string      `json:"id"`
	Name           string      `json:"name"`
	Description    string      `json:"description"`
	URL            string      `json:"url"`
	State          string      `json:"state"`
	DisabledReason string      `json:"disabled_reason"`
	CreatedAt      webhookTime `json:"created_at"`
	UpdatedAt      webhookTime `json:"updated_at"`
	EnabledEvents  []string    `json:"enabled_events"`
}

func scanWebhook(row pgx.Row) (webhookEndpoint, error) {
	var e webhookEndpoint
	err := row.Scan(&e.ID, &e.Name, &e.Description, &e.URL, &e.State, &e.DisabledReason, &e.CreatedAt.Time, &e.UpdatedAt.Time)
	if errors.Is(err, pgx.ErrNoRows) {
		return e, errNotFound("Not found")
	}
	e.EnabledEvents = []string{webhook.OutcomeEnded}
	return e, err
}

func checkWebhookAdmin(r *http.Request) error {
	session, err := requireCookieSession(r)
	if err != nil {
		return err
	}
	if session.WorkspaceRole != workspace.Admin {
		return errForbidden("a workspace administrator is required")
	}
	if id := r.PathValue("id"); id != "" && !domain.WellFormedID(id, "wep") {
		return errNotFound("Not found")
	}
	return consoleOrganization(r)
}

func (s *server) createWebhook(r *http.Request) (any, error) {
	if err := checkWebhookAdmin(r); err != nil {
		return nil, err
	}
	obj, err := decodeObject(r)
	if err != nil {
		return nil, err
	}
	if err = rejectUnknownKeys(obj, "url", "name", "description", "enabled_events"); err != nil {
		return nil, err
	}
	name, err := requiredString(obj, "name")
	if err != nil || strings.TrimSpace(name) == "" {
		return nil, errInvalid("name is required")
	}
	address, err := requiredString(obj, "url")
	if err != nil || !egress.ValidPublicHTTPSURL(address) {
		return nil, errInvalid("url must use HTTPS on port 443 with a public hostname")
	}
	description, _, _, err := stringField(obj, "description")
	if err != nil {
		return nil, err
	}
	var kinds []string
	if json.Unmarshal(obj["enabled_events"], &kinds) != nil || len(kinds) != 1 || kinds[0] != webhook.OutcomeEnded {
		return nil, errInvalid("enabled_events must contain only %s", webhook.OutcomeEnded)
	}
	if s.cipher == nil {
		return nil, &apiError{http.StatusInternalServerError, errTypeAPI, "webhook signing requires a configured secrets cipher"}
	}
	ctx := r.Context()
	var key [32]byte
	rand.Read(key[:])
	secret := "whsec_" + base64.StdEncoding.EncodeToString(key[:])
	sealed, keyID, err := s.cipher.Encrypt(ctx, []byte(secret))
	if err != nil {
		return nil, errors.New("cannot seal webhook signing secret")
	}
	tx, err := s.beginCredentialMutation(r)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	e, err := scanWebhook(tx.QueryRow(ctx, `INSERT INTO webhook_endpoints
        (id,workspace_id,name,description,url,signing_secret,key_id)
        VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING `+webhookColumns,
		domain.NewID("wep").String(), workspace.ID(ctx), name, description, address, sealed, keyID))
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return struct {
		webhookEndpoint
		SigningSecret string `json:"signing_secret"`
	}{e, secret}, nil
}

func (s *server) listWebhooks(r *http.Request) (any, error) {
	if err := checkWebhookAdmin(r); err != nil {
		return nil, err
	}
	q, err := managementQuery(r, "limit", "page")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	p, err := parsePage(workspace.ID(ctx), q)
	if err != nil {
		return nil, err
	}
	var at *time.Time
	var id string
	if p.cur != nil {
		if p.cur.foreignToTime(cursorWebhooks) || p.cur.dir != dirNext || !domain.WellFormedID(p.cur.id, "wep") {
			return nil, errPageCursor
		}
		at, id = &p.cur.t, p.cur.id
	}
	rows, err := s.pool.Query(ctx, `SELECT `+webhookColumns+` FROM webhook_endpoints
        WHERE workspace_id=$1 AND ($2::timestamptz IS NULL OR (created_at,id)<($2,$3))
        ORDER BY created_at DESC,id DESC LIMIT $4`, workspace.ID(ctx), at, id, p.limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	data := []webhookEndpoint{}
	for rows.Next() {
		e, err := scanWebhook(rows)
		if err != nil {
			return nil, err
		}
		data = append(data, e)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	var next *string
	if len(data) > p.limit {
		data = data[:p.limit]
		last := data[len(data)-1]
		cursor := encodeTimeCursor(p.space, cursorWebhooks, dirNext, last.CreatedAt.Time, last.ID)
		next = &cursor
	}
	return struct {
		Data []webhookEndpoint `json:"data"`
		Next *string           `json:"next_page"`
	}{data, next}, nil
}

func (s *server) getWebhook(r *http.Request) (any, error) {
	if err := checkWebhookAdmin(r); err != nil {
		return nil, err
	}
	ctx := r.Context()
	return scanWebhook(s.pool.QueryRow(ctx, `SELECT `+webhookColumns+` FROM webhook_endpoints
        WHERE workspace_id=$1 AND id=$2`, workspace.ID(ctx), r.PathValue("id")))
}

func (s *server) updateWebhook(r *http.Request) (any, error) {
	if err := checkWebhookAdmin(r); err != nil {
		return nil, err
	}
	obj, err := decodeObject(r)
	if err != nil {
		return nil, err
	}
	state, err := requiredString(obj, "state")
	if err != nil || len(obj) != 1 || state != "enabled" && state != "disabled" {
		return nil, errInvalid("specify only state, either enabled or disabled")
	}
	tx, err := s.beginCredentialMutation(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	defer tx.Rollback(ctx)
	e, err := scanWebhook(tx.QueryRow(ctx, `UPDATE webhook_endpoints SET state=$3,
        failing_since=CASE WHEN state=$3 THEN failing_since END,
        lease_until=CASE WHEN state=$3 THEN lease_until END,
        disabled_reason=CASE WHEN state=$3 THEN disabled_reason ELSE '' END,
        updated_at=clock_timestamp() WHERE workspace_id=$1 AND id=$2 RETURNING `+webhookColumns,
		workspace.ID(ctx), r.PathValue("id"), state))
	if err != nil {
		return nil, err
	}
	return e, tx.Commit(ctx)
}

func (s *server) deleteWebhook(r *http.Request) (any, error) {
	if err := checkWebhookAdmin(r); err != nil {
		return nil, err
	}
	tx, err := s.beginCredentialMutation(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	defer tx.Rollback(ctx)
	id := r.PathValue("id")
	tag, err := tx.Exec(ctx, `DELETE FROM webhook_endpoints WHERE workspace_id=$1 AND id=$2`, workspace.ID(ctx), id)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, errNotFound("Not found")
	}
	return map[string]string{"type": "webhook_endpoint_deleted", "id": id}, tx.Commit(ctx)
}
