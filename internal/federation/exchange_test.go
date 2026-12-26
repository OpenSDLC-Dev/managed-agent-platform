package federation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/clioauth"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity/identitytest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/principal"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

func TestExchangeConsumesAssertionAcrossRules(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	p := pgtest.NewPool(t)
	idp := identitytest.NewIdP(t)
	var keys JWKS
	if err := json.Unmarshal(readKeys(t, idp), &keys); err != nil {
		t.Fatal(err)
	}
	keys.Type = "inline"
	resolver := NewResolver()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	account := domain.NewID(domain.PrefixPrincipal).String()
	exec(`INSERT INTO principals(id,issuer,subject,kind,role) VALUES ($1,'test','jobs','service_account','developer')`, account)
	exec(`INSERT INTO workspace_memberships(workspace_id,principal_id,role)
		VALUES ('default',$1,'developer') ON CONFLICT (workspace_id,principal_id) DO UPDATE SET role='developer'`, account)
	const issuer = "https://idp.example.com/team"
	exec(`INSERT INTO federation_issuers(id,name,issuer_url,jwks) VALUES ('issuer','CI',$1,$2)`, issuer, keys)
	for _, id := range []string{"one", "two"} {
		exec(`INSERT INTO federation_rules(id,name,issuer_id,principal_id,workspace_id,scope,matcher,token_lifetime_seconds)
			VALUES ($1,'test','issuer',$2,'default','workspace:developer','{"audience":"jobs","subject_prefix":"repo:team/*"}',600)`, id, account)
	}
	var now time.Time
	if err := p.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	mint := func(jti string) string {
		claims := map[string]any{"iss": issuer, "sub": "repo:team/build", "aud": "jobs", "iat": now.Unix() - 30, "exp": now.Unix() + 300}
		if jti != "" {
			claims["jti"] = jti
		}
		return idp.Mint(t, claims)
	}
	in := ExchangeRequest{OrganizationID: clioauth.OrganizationID, RuleID: "one", ServiceAccountID: principal.PublicID(account, "service_account"), WorkspaceID: workspace.DefaultPublicID, Assertion: mint("shared")}
	deny := func(bad ExchangeRequest) {
		t.Helper()
		if tok, err := resolver.Exchange(ctx, p, bad); !errors.Is(err, ErrDenied) || tok != (Token{}) {
			t.Fatalf("invalid exchange returned token=%t err=%v", tok.AccessToken != "", err)
		}
	}
	for _, field := range []string{"organization", "account", "workspace", "rule", "assertion"} {
		bad := in
		switch field {
		case "organization":
			bad.OrganizationID = "00000000-0000-4000-8000-000000000003"
		case "account":
			bad.ServiceAccountID = "svac_other"
		case "workspace":
			bad.WorkspaceID = "wrkspc_other"
		case "rule":
			bad.RuleID = "unknown"
		case "assertion":
			bad.Assertion = "not-a-jwt"
		}
		deny(bad)
	}
	// A subsequent rollback must free the JTI and discard its token.
	const abort = "abort transaction"
	g := grant{issuer: Issuer{URL: issuer}, principal: account, workspace: workspace.Default, ruleRevision: 1, issuerRevision: 1}
	a, err := resolver.verify(ctx, Issuer{URL: issuer, Source: keys, MaxLifetime: 3600, CheckJTI: true}, Match{Audience: "jobs", SubjectPrefix: "repo:team/*"}, in.Assertion)
	if err != nil {
		t.Fatal(err)
	}
	err = pgx.BeginTxFunc(ctx, p, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := g.issue(ctx, tx, "one", a); err != nil {
			return err
		}
		return errors.New(abort)
	})
	if err == nil || err.Error() != abort {
		t.Fatalf("rollback: %v", err)
	}
	const n = 24
	var wg sync.WaitGroup
	type reply struct {
		token Token
		err   error
	}
	start := make(chan struct{})
	results := make(chan reply, n)
	for i := range n {
		req := in
		if i%2 != 0 {
			req.RuleID = "two"
		}
		wg.Go(func() {
			<-start
			tok, err := resolver.Exchange(ctx, p, req)
			results <- reply{tok, err}
		})
	}
	close(start)
	wg.Wait()
	close(results)
	var winner Token
	var accepted, denied int
	for res := range results {
		if res.err == nil {
			accepted++
			winner = res.token
		} else if errors.Is(res.err, ErrDenied) && res.token == (Token{}) {
			denied++
		} else {
			t.Fatalf("exchange: %v", res.err)
		}
	}
	if accepted != 1 || denied != n-1 || !IsAccess(winner.AccessToken) || winner.Scope != string(Developer) || winner.ExpiresIn != 600 || winner.TokenType != "Bearer" {
		t.Fatalf("accepted=%d denied=%d token fields valid=%t", accepted, denied, IsAccess(winner.AccessToken))
	}
	if IsAccess(AccessPrefix + strings.Repeat("a", 39)) {
		t.Fatal("overlapped a human access token")
	}
	auth, err := Authenticate(ctx, p, winner.AccessToken)
	if err != nil || auth.PrincipalID != account || !auth.Allows(Developer) || auth.Allows(Inference) || auth.WorkspaceID != in.WorkspaceID {
		t.Fatalf("grant: %v", err)
	}
	var complete bool
	if err := p.QueryRow(ctx, `SELECT (SELECT count(*) FROM federation_tokens)=1
		AND (SELECT count(*) FROM federation_assertions)=1
		AND NOT EXISTS (SELECT FROM federation_tokens WHERE access_hash=$1)`, winner.AccessToken).Scan(&complete); err != nil || !complete {
		t.Fatalf("partial or plaintext writes: %v", err)
	}

	// Idle deployments need no cleaner. Successful exchanges drain a
	// bounded backlog without waiting for another replica's cleanup.
	exec(`INSERT INTO federation_tokens(access_hash,rule_id,rule_revision,issuer_revision,expires_at)
		SELECT 'expired'||n,'one',1,1,statement_timestamp()-interval '1 day' FROM generate_series(1,40) n`)
	exec(`INSERT INTO federation_assertions(issuer_url,jti_hash,expires_at)
		SELECT $1,sha256(n::text::bytea),statement_timestamp()-interval '1 day' FROM generate_series(1,40) n`, issuer)
	hold, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(context.Background())
	for _, q := range []string{
		`SELECT 1 FROM federation_tokens WHERE access_hash='expired1' FOR UPDATE`,
		`SELECT 1 FROM federation_assertions WHERE jti_hash=sha256('1'::bytea) FOR UPDATE`,
	} {
		if err := hold.QueryRow(ctx, q).Scan(nil); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []int{8, 1, 0} {
		if i == 2 {
			if err := hold.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
		}
		next := in
		next.Assertion = mint("")
		if _, err := resolver.Exchange(ctx, p, next); err != nil {
			t.Fatal(err)
		}
		var tokens, assertions int
		if err := p.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM federation_tokens WHERE expires_at <= statement_timestamp()),
			(SELECT count(*) FROM federation_assertions WHERE expires_at <= statement_timestamp())`).Scan(&tokens, &assertions); err != nil {
			t.Fatal(err)
		}
		if tokens != want || assertions != want {
			t.Fatalf("expired tokens=%d assertions=%d, want %d each", tokens, assertions, want)
		}
	}
	if _, err := Authenticate(ctx, p, winner.AccessToken); err != nil {
		t.Fatal(err)
	}
	deny(in)

	// Re-enabling a rule cannot revive its previous tokens.
	exec(`UPDATE federation_rules SET enabled=false`)
	exec(`UPDATE federation_rules SET enabled=true`)
	if _, err := Authenticate(ctx, p, winner.AccessToken); !errors.Is(err, ErrDenied) {
		t.Fatal("rule replay", err)
	}
	deny(in)
	in.Assertion = mint("")
	in.ServiceAccountID, in.WorkspaceID = "", ""
	for range 2 {
		if _, err := resolver.Exchange(ctx, p, in); err != nil {
			t.Fatal(err)
		}
	}
	in.Assertion = mint("new")
	fresh, err := resolver.Exchange(ctx, p, in)
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE federation_issuers SET check_jti=false`)
	if _, err := Authenticate(ctx, p, fresh.AccessToken); !errors.Is(err, ErrDenied) {
		t.Fatal("issuer rotation", err)
	}
	for range 2 {
		if _, err := resolver.Exchange(ctx, p, in); err != nil {
			t.Fatal(err)
		}
	}
}
