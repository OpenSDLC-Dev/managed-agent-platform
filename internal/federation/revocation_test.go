package federation

import (
	"errors"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
)

func TestWorkloadLossIsPermanent(t *testing.T) {
	p := pgtest.NewPool(t)
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO principals(id,issuer,subject,kind,role) VALUES ('principal_jobs','test','jobs','service_account','admin');
		INSERT INTO workspace_memberships(workspace_id,principal_id,role) VALUES ('default','principal_jobs','admin');
		INSERT INTO federation_issuers(id,name,issuer_url,jwks) VALUES ('issuer','ci','https://ci.example','{}');
		INSERT INTO federation_rules(id,name,issuer_id,principal_id,workspace_id,matcher,scope,environment_ids)
			SELECT id,id,'issuer','principal_jobs','default','{"audience":"ci","subject_prefix":"run"}',scope,ids FROM (VALUES
			('fleet','org:admin',ARRAY['env_worker']),
			('audit','org:admin','{}'::text[]),
			('dev','workspace:developer','{}'::text[]),
			('model','workspace:inference','{}'::text[])) AS inputs(id,scope,ids)`)
	token := func(id, letter string) string {
		t.Helper()
		token := AccessPrefix + strings.Repeat(letter, 43)
		exec(`INSERT INTO federation_tokens(access_hash,rule_id,rule_revision,issuer_revision,expires_at)
			SELECT $1,id,revision,1,clock_timestamp()+interval '1 hour' FROM federation_rules WHERE id=$2`, apikey.Hash(token), id)
		return token
	}
	fleet, audit, dev, model := token("fleet", "a"), token("audit", "b"), token("dev", "c"), token("model", "d")
	check := func(raw string, live bool) Authority {
		t.Helper()
		a, err := Authenticate(ctx, p, raw)
		if (live && (err != nil || !a.CanExchange())) || (!live && !errors.Is(err, ErrDenied)) {
			t.Fatalf("live=%t, scope=%v err=%v", live, a.Scope, err)
		}
		return a
	}
	if f := check(fleet, true); !f.MayIssueKey("env_worker") || f.Allows(OrgAdmin) || f.MayIssueKey("env_other") {
		t.Error("fleet confused with audit or wrong environment")
	}
	if a := check(audit, true); !a.Allows(OrgAdmin) || a.MayIssueKey("env_worker") {
		t.Fatal("audit scope")
	}
	const demote = `UPDATE principals SET role='developer' WHERE id='principal_jobs'`
	const promote = `UPDATE principals SET role='admin' WHERE id='principal_jobs'`
	exec(demote)
	exec(promote)
	check(audit, false)
	check(fleet, true) // the explicit workspace admin grant never lapsed
	check(dev, true)
	exec(demote)
	exec(`UPDATE workspace_memberships SET role='developer' WHERE principal_id='principal_jobs'`)
	exec(`UPDATE workspace_memberships SET role='admin' WHERE principal_id='principal_jobs'`)
	check(fleet, false)
	check(dev, true)
	check(model, true)
	exec(`DELETE FROM workspace_memberships WHERE principal_id='principal_jobs' AND workspace_id='default'`)
	exec(`INSERT INTO workspace_memberships(workspace_id,principal_id,role) VALUES ('default','principal_jobs','admin')`)
	check(dev, false)
	check(model, false)
	second := token("fleet", "e")
	check(second, true)
	exec(`UPDATE principals SET status='deactivated' WHERE id='principal_jobs'`)
	exec(`UPDATE principals SET status='active' WHERE id='principal_jobs'`)
	check(second, false)
}
