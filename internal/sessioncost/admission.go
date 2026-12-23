package sessioncost

import (
	"context"
	"encoding/json"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

type PriceStatus int

const (
	MissingPrice PriceStatus = iota
	PricesReady
	NoPricedTarget
	IncompleteModelPrices
)

// CheckPrices checks the resolved root and callable roster. The gateway's exact
// alias wins over its wildcard, including when that exact alias has no target.
func CheckPrices(ctx context.Context, db DB, agent domain.ResolvedAgent, currency string) (PriceStatus, error) {
	models := []string{agent.Model.ID}
	tools := append([]json.RawMessage(nil), agent.Tools...)
	var roster struct {
		Agents []domain.ResolvedAgent `json:"agents"`
	}
	if len(agent.Multiagent) > 0 {
		if err := json.Unmarshal(agent.Multiagent, &roster); err != nil {
			return MissingPrice, err
		}
		for _, member := range roster.Agents {
			models = append(models, member.Model.ID)
			tools = append(tools, member.Tools...)
		}
	}
	search := false
	for _, raw := range tools {
		var kind struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &kind); err != nil {
			return MissingPrice, err
		}
		if kind.Type != "agent_toolset_20260401" {
			continue
		}
		builtins, err := toolset.Policies(raw)
		if err != nil {
			return MissingPrice, err
		}
		if _, ok := builtins["web_search"]; ok {
			search = true
			break
		}
	}
	// A CNY organization limit already excludes incomplete and foreign quotes
	// at dispatch. Every callable model still needs its own qualifying route.
	var tariffs, selective, all, each bool
	err := db.QueryRow(ctx, `WITH requested AS (SELECT DISTINCT unnest($1::text[]) AS model),
		models AS (SELECT CASE WHEN b.routes ? m.model THEN coalesce(nullif(b.routes->>m.model,''),CASE WHEN b.routes->>m.model='' THEN m.model END)
		                       ELSE coalesce(nullif(b.routes->>'*',''),CASE WHEN b.routes->>'*'='' THEN m.model END) END AS name
		    FROM requested m LEFT JOIN session_billing_routes b ON true),
		routes AS (SELECT bool_and(eligible.complete IS TRUE) AS all_priced,
		                   bool_or(eligible.complete IS TRUE) AS has_price
		    FROM models m
		    LEFT JOIN LATERAL (SELECT a.name,a.kind FROM modelgateway.aliases a WHERE m.name IS NOT NULL AND a.name IN (m.name,'*')
		                       ORDER BY (a.name=m.name) DESC LIMIT 1) a ON true
		    LEFT JOIN LATERAL (
		      SELECT d.price_currency='CNY'
		          AND d.price_input<'Infinity'::numeric AND d.price_output<'Infinity'::numeric
		          AND d.price_cache_write<'Infinity'::numeric AND d.price_cache_read<'Infinity'::numeric AS complete
		      FROM modelgateway.alias_targets t JOIN modelgateway.deployments d ON d.id=t.deployment_id AND d.enabled
		      JOIN modelgateway.providers p ON p.id=d.provider_id AND p.enabled
		      WHERE t.alias=a.name AND a.kind='chat' AND EXISTS (
		        SELECT FROM modelgateway.credentials c WHERE c.provider_id=p.id AND c.enabled AND
		           (p.anthropic_base_url IS NOT NULL AND 'anthropic'=ANY(c.protocols)
		         OR p.openai_base_url IS NOT NULL AND 'openai'=ANY(c.protocols)
		         OR p.gemini_base_url IS NOT NULL AND 'gemini'=ANY(c.protocols)))) eligible ON true
		    GROUP BY m.name
		) SELECT coalesce((
			SELECT runtime_per_hour IS NOT NULL AND (NOT $2 OR search_per_request IS NOT NULL)
		    FROM modelgateway.session_tariffs WHERE currency='CNY' AND effective_at<=clock_timestamp() ORDER BY effective_at DESC LIMIT 1),false),
		    $4::text='CNY' AND EXISTS (
		        SELECT FROM workspaces w JOIN modelgateway.spend_limits l ON l.org_id=w.org_id
		        WHERE w.id=$3 AND l.limit_minor IS NOT NULL),
		    bool_and(all_priced),bool_and(has_price) FROM routes`,
		models, search, workspace.ID(ctx), currency).Scan(&tariffs, &selective, &all, &each)
	switch {
	case err != nil || !tariffs:
		return MissingPrice, err
	case all || selective && each:
		return PricesReady, nil
	case selective:
		return NoPricedTarget, nil
	case currency == domain.SessionCurrency:
		// A future price edit can unblock an existing CNY session without
		// dropping its budget. New sessions still require PricesReady.
		return IncompleteModelPrices, nil
	default:
		return MissingPrice, nil
	}
}
