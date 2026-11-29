package sessioncost

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// A successful search is metered once by its tool-use event ID, even when
// its result is delivered again. Invalid input and unsuccessful searches cost nothing.
func QuoteSearch(ctx context.Context, db DB, sid, thread, call string) error {
	_, err := db.Exec(ctx, `INSERT INTO session_cost_entries(workspace_id,session_id,thread_id,kind,source_id,rates)
	  SELECT s.workspace_id,s.id,$2,'web_search',$3,jsonb_build_object('usd_per_request',r.search_usd_per_request,'effective_at',r.effective_at)
	  FROM sessions s LEFT JOIN LATERAL (SELECT * FROM modelgateway.session_tariffs
	      WHERE effective_at<=clock_timestamp() ORDER BY effective_at DESC LIMIT 1) r ON true
	  WHERE s.id=$1 ON CONFLICT DO NOTHING`, sid, Thread(sid, thread), call)
	return err
}

func SettleWebTool(ctx context.Context, tx pgx.Tx, sid, thread, kind, call string) error {
	thread = Thread(sid, thread)
	if kind == "web_fetch" {
		_, err := tx.Exec(ctx, `INSERT INTO session_cost_entries(workspace_id,session_id,thread_id,kind,source_id,rates,quantities,units,settled)
			SELECT workspace_id,id,$2,'web_fetch',$3,'{"usd_per_request":0}','{"requests":1}',0,true FROM sessions WHERE id=$1
			ON CONFLICT DO NOTHING`, sid, thread, call)
		if err != nil {
			return err
		}
		return Refresh(ctx, tx, sid, thread)
	}
	_, err := tx.Exec(ctx, `UPDATE session_cost_entries SET quantities='{"requests":1}',settled=true,
		units=(rates->>'usd_per_request')::numeric*3600000000 WHERE session_id=$1
		AND kind='web_search' AND source_id=$2 AND NOT settled`, sid, call)
	if err != nil {
		return err
	}
	return Refresh(ctx, tx, sid, Thread(sid, thread))
}
