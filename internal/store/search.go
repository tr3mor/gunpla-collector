package store

import (
	"context"
	"fmt"

	"gunpla-collector/internal/scraper"
)

// SetSearchRow is one (shop, set) pair as shown in the search UI: the set's
// current price (its most recent price_history row) plus the lowest price
// ever recorded for it, regardless of when.
type SetSearchRow struct {
	SetID int64
	// ProductID groups listings of the same kit across shops; 0 until
	// `match` has run.
	ProductID   int64
	ProductName string
	MatchMethod string
	ShopSlug    string
	ShopName    string
	Name        string
	Grade       string
	URL         string
	// CurrentCents/Currency are the shop's own price; LowestCents is the
	// lowest of those ever recorded.
	CurrentCents int
	Currency     string
	Availability scraper.Availability
	LowestCents  int
	// EURCents and LowestEURCents are the same prices in EUR, converted when
	// they were collected. HasEUR is false for a currency that had no rate:
	// such a listing is shown in its own currency and isn't comparable.
	EURCents       int
	LowestEURCents int
	HasEUR         bool
	ScrapedAt      string
	// Removed is true once the shop no longer lists the set; its prices are
	// then the last ones seen, and RemovedAt says when it went missing.
	Removed   bool
	RemovedAt string
	// LastInStockAt is the latest run that saw the set in stock; empty if
	// none did.
	LastInStockAt string
}

// SearchSets returns every currently-active set (optionally scoped to one
// shop by slug), each with its current and lowest-ever price joined in.
// Name/regexp filtering happens in the caller (internal/web), not here —
// the result set is small enough for a personal catalog that filtering in
// Go avoids needing a SQLite regexp extension.
func (s *Store) SearchSets(ctx context.Context, shopSlug string) ([]SetSearchRow, error) {
	return s.searchSets(ctx, shopSlug, false)
}

// SearchAllSets is SearchSets including sets the shop no longer lists,
// shown with the last price seen.
func (s *Store) SearchAllSets(ctx context.Context, shopSlug string) ([]SetSearchRow, error) {
	return s.searchSets(ctx, shopSlug, true)
}

func (s *Store) searchSets(ctx context.Context, shopSlug string, includeRemoved bool) ([]SetSearchRow, error) {
	query := `
		SELECT s.id, COALESCE(s.product_id, 0), COALESCE(p.name, ''), COALESCE(s.match_method, ''),
		       sh.slug, sh.name, s.name, COALESCE(s.grade, ''), s.url,
		       cur.price_cents, cur.currency, COALESCE(cur.availability, ''), cur.scraped_at,
		       low.min_price, COALESCE(cur.eur_cents, 0), COALESCE(low.min_eur, 0), cur.eur_cents IS NOT NULL,
		       s.is_active = 0, COALESCE(s.removed_at, ''), COALESCE(stk.last_at, '')
		FROM sets s
		JOIN shops sh ON sh.id = s.shop_id
		LEFT JOIN products p ON p.id = s.product_id
		JOIN (
			SELECT set_id, price_cents, currency, eur_cents, availability, scraped_at
			FROM price_history
			WHERE id IN (SELECT MAX(id) FROM price_history GROUP BY set_id)
		) cur ON cur.set_id = s.id
		JOIN (
			SELECT set_id, MIN(price_cents) AS min_price, MIN(eur_cents) AS min_eur
			FROM price_history
			GROUP BY set_id
		) low ON low.set_id = s.id
		LEFT JOIN (
			SELECT set_id, MAX(scraped_at) AS last_at
			FROM price_history
			WHERE availability = 'in_stock'
			GROUP BY set_id
		) stk ON stk.set_id = s.id
		WHERE 1 = 1`
	if !includeRemoved {
		query += ` AND s.is_active = 1`
	}
	args := []any{}
	if shopSlug != "" {
		query += ` AND sh.slug = ?`
		args = append(args, shopSlug)
	}
	query += ` ORDER BY s.name, sh.slug`

	rows, err := s.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query search sets: %w", err)
	}
	defer rows.Close()

	var results []SetSearchRow
	for rows.Next() {
		var r SetSearchRow
		if err := rows.Scan(&r.SetID, &r.ProductID, &r.ProductName, &r.MatchMethod, &r.ShopSlug, &r.ShopName, &r.Name, &r.Grade, &r.URL,
			&r.CurrentCents, &r.Currency, &r.Availability, &r.ScrapedAt, &r.LowestCents,
			&r.EURCents, &r.LowestEURCents, &r.HasEUR,
			&r.Removed, &r.RemovedAt, &r.LastInStockAt); err != nil {
			return nil, fmt.Errorf("scan search row: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}
