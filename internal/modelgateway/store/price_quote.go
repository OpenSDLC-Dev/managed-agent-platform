package store

import (
	"context"
	"errors"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sessioncost"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// PriceQuote holds the exact rates of one upstream attempt. Keep numeric
// precision through settlement, even if the catalogue changes in flight.
type PriceQuote struct {
	deployment string
	rates      sessioncost.ModelRates
}

var ErrUnpriced = errors.New("the serving deployment has no complete CNY price")

// recordCurrency leaves partially priced calls out of the monthly cap,
// including calls that were already running when the cap was enabled.
func (q *PriceQuote) recordCurrency() string {
	r := q.rates
	for _, price := range [...]pgtype.Numeric{r.Input, r.Output, r.CacheWrite, r.CacheRead} {
		if !price.Valid || price.NaN || price.InfinityModifier != pgtype.Finite {
			return ""
		}
	}
	return r.Currency
}

func priceQuote(dep string, rates sessioncost.ModelRates, requireCNY bool) (*PriceQuote, error) {
	p := &PriceQuote{deployment: dep, rates: rates}
	if requireCNY && p.recordCurrency() != "CNY" {
		return nil, ErrUnpriced
	}
	return p, nil
}

// QuoteDeployment reads through the catalogue cache at dispatch. With no
// cap a stale route can still be unpriced. Never pick up a later price.
func (s *Store) QuoteDeployment(ctx context.Context, dep string, requireCNY bool) (*PriceQuote, error) {
	row := s.pool.QueryRow(ctx, `SELECT price_currency, price_input, price_output, price_cache_write, price_cache_read
  FROM modelgateway.deployments WHERE id=$1`, dep)
	var rates sessioncost.ModelRates
	err := row.Scan(&rates.Currency, &rates.Input, &rates.Output, &rates.CacheWrite, &rates.CacheRead)
	if errors.Is(err, pgx.ErrNoRows) {
		rates = sessioncost.ModelRates{}
	} else if err != nil {
		return nil, err
	}
	return priceQuote(dep, rates, requireCNY)
}
