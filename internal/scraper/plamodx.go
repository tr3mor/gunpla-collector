package scraper

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	plamodxSlug     = "plamodx"
	plamodxName     = "PlamoDX"
	plamodxHost     = "https://plamodx.nl"
	plamodxBaseURL  = plamodxHost + "/product-category/gunpla/"
	plamodxCurrency = "EUR"
	// WooCommerce's Store API caps per_page at 100; a higher value returns
	// a 400.
	plamodxPageLimit = 100
)

// plamodxCategories maps this store's WooCommerce category slugs to the
// grade their kits get: the grade codes we track (MG/HG/RG/PG, matching
// GeeksHeaven/Gundam Store), plus third-party kits with no grade. plamodx.nl is a general hobby store
// with a separate "Decals" taxonomy branch that reuses the exact same
// display names ("High Grade (HG)" etc. under decals/hg, decals/mg, ...),
// so matching by category title alone (as GeeksHeaven does) would also
// pull in decal sheets. These slugs — confirmed by hand against
// /wp-json/wc/store/v1/products/categories — are the ones nested under the
// "Gunpla" category (id 225), not the "Decals" one (id 234).
var plamodxCategories = []struct {
	slug  string
	grade string
}{
	// Kits by other makers (SNAA, Motor Nuclear, ...), under "Model kits"
	// rather than "Gunpla". Some names say "MG 1/100" or "PG 1/60" for the
	// scale they copy, so no grade is guessed. Read first, so that a kit
	// also filed under a grade category below gets that grade.
	{"third-party", ""},
	{"master-grade-mg", "MG"},
	{"high-grade-hg", "HG"},
	{"real-grade-rg", "RG"},
	{"perfect-grade-pg", "PG"},
	// MGEX is a separate category here, not part of master-grade-mg. The
	// other shops file MGEX kits under MG, so use the same grade.
	{"mgex", "MG"},
}

type PlamoDX struct {
	fetcher httpFetcher
	host    string // scheme+host, overridable in tests
	baseURL string
}

func NewPlamoDX() *PlamoDX {
	return &PlamoDX{
		fetcher: httpFetcher{
			httpClient:   &http.Client{Timeout: 20 * time.Second},
			userAgent:    defaultUserAgent,
			retries:      defaultRetries,
			retryBackoff: defaultRetryBackoff,
			// robots.txt specifies no Crawl-delay for this store, so this
			// is a conservative self-imposed choice rather than one
			// derived from site policy.
			delay:  time.Second,
			jitter: 300 * time.Millisecond,
		},
		host:    plamodxHost,
		baseURL: plamodxBaseURL,
	}
}

func (p *PlamoDX) ShopSlug() string { return plamodxSlug }
func (p *PlamoDX) ShopName() string { return plamodxName }
func (p *PlamoDX) BaseURL() string  { return p.baseURL }

// --- WooCommerce Store API response shapes ---
// (https://github.com/woocommerce/woocommerce/blob/trunk/plugins/woocommerce/src/StoreApi — the
// public, unauthenticated `/wp-json/wc/store/v1/products` endpoint a
// storefront's own product listing fetches client-side.)

type wcStoreProduct struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Permalink string `json:"permalink"`
	SKU       string `json:"sku"`
	IsInStock bool   `json:"is_in_stock"`
	Prices    struct {
		Price             string `json:"price"` // integer string in minor units, e.g. "3599" for €35.99
		CurrencyMinorUnit int    `json:"currency_minor_unit"`
	} `json:"prices"`
}

func (p *PlamoDX) FetchAll(ctx context.Context) ([]ScrapedSet, error) {
	seen := map[string]ScrapedSet{}

	for _, cat := range plamodxCategories {
		for page := 1; ; page++ {
			pageURL := fmt.Sprintf("%s/wp-json/wc/store/v1/products?category=%s&per_page=%d&page=%d", p.host, cat.slug, plamodxPageLimit, page)
			var products []wcStoreProduct
			if err := p.fetcher.getJSON(ctx, pageURL, &products); err != nil {
				return nil, fmt.Errorf("category %s page %d: %w", cat.slug, page, err)
			}
			if len(products) == 0 {
				break
			}

			for _, prod := range products {
				priceCents, err := centsFromMinorUnitString(prod.Prices.Price, prod.Prices.CurrencyMinorUnit)
				if err != nil {
					return nil, fmt.Errorf("parse price for product %d (%s): %w", prod.ID, prod.Name, err)
				}
				extID := strconv.FormatInt(prod.ID, 10)
				name, availability := plamodxAvailability(html.UnescapeString(prod.Name), prod.IsInStock)
				set := ScrapedSet{
					ExternalID:   extID,
					URL:          prod.Permalink,
					Name:         name,
					Grade:        cat.grade,
					PriceCents:   priceCents,
					Currency:     plamodxCurrency,
					Availability: availability,
					SKU:          prod.SKU,
				}
				seen[extID] = set // last category to see a product wins; harmless if grades overlap
			}

			if len(products) < plamodxPageLimit {
				break // short page: this was the last one
			}
		}
	}

	if len(seen) == 0 {
		return nil, fmt.Errorf("no products found across the tracked categories — site structure may have changed")
	}

	sets := make([]ScrapedSet, 0, len(seen))
	for _, s := range seen {
		sets = append(sets, s)
	}
	sort.Slice(sets, func(i, j int) bool { return sets[i].ExternalID < sets[j].ExternalID })
	return sets, nil
}

var (
	// plamodxPreorderRe finds the pre-order marker the store writes into a
	// product name, e.g. "[Pre-Order] SNAA Model – ... (ETA: 02-2027)"; the
	// API's stock flag says only that it can be ordered.
	plamodxPreorderRe = regexp.MustCompile(`(?i)\bpre-?orders?\b`)
	// plamodxPreorderPrefix is that marker at the start of the name,
	// stripped so the name reads like the released product's. The ETA is
	// kept: it is the arrival date reports show.
	plamodxPreorderPrefix = regexp.MustCompile(`(?i)^\s*[\[(]?\s*pre-?order\s*[\])]?\s*[-–:]?\s*`)
)

// plamodxAvailability returns the listing's name and availability: a
// pre-order when the name says so and it can still be ordered, else the
// stock flag. A sold-out pre-order is out of stock.
func plamodxAvailability(name string, inStock bool) (string, Availability) {
	if !plamodxPreorderRe.MatchString(name) {
		return name, AvailabilityFromBool(inStock)
	}
	if stripped := strings.TrimSpace(plamodxPreorderPrefix.ReplaceAllString(name, "")); stripped != "" {
		name = stripped
	}
	if !inStock {
		return name, AvailabilityOutOfStock
	}
	return name, AvailabilityPreorder
}
