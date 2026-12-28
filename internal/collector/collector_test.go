package collector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"gunpla-collector/internal/fx"
	"gunpla-collector/internal/scraper"
	"gunpla-collector/internal/store"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// --- fakeStore: minimal in-memory implementation of the Store interface ---

type runRecord struct {
	shopID    int64
	status    string
	setsFound int
	err       string
}

type priceRecord struct {
	setID        int64
	runID        int64
	priceCents   int
	availability scraper.Availability
}

type fakeStore struct {
	nextRunID       int64
	nextSetID       int64
	runs            map[int64]*runRecord
	setIDByExtID    map[string]int64
	priceHistory    []priceRecord
	deactivateCalls [][]string
	upsertCalls     int
	eans            map[string]string // external id -> EAN as last applied
	eanChecks       map[string]store.EANCheck
	recordCalls     [][]store.EANLookup
	appliedRates    fx.Rates // rates passed to the last ApplyRun
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		runs:         map[int64]*runRecord{},
		setIDByExtID: map[string]int64{},
		eans:         map[string]string{},
		eanChecks:    map[string]store.EANCheck{},
	}
}

func (f *fakeStore) EANChecks(ctx context.Context, shopID int64) (map[string]store.EANCheck, error) {
	out := map[string]store.EANCheck{}
	for id, c := range f.eanChecks {
		out[id] = c
	}
	for id, ean := range f.eans {
		c := out[id]
		c.EAN = ean
		out[id] = c
	}
	return out, nil
}

func (f *fakeStore) RecordEANLookups(ctx context.Context, shopID int64, lookups []store.EANLookup, now string) error {
	f.recordCalls = append(f.recordCalls, append([]store.EANLookup(nil), lookups...))
	for _, l := range lookups {
		if l.EAN != "" {
			f.eans[l.ExternalID] = l.EAN
		}
		c := f.eanChecks[l.ExternalID]
		c.CheckedAt = now
		f.eanChecks[l.ExternalID] = c
	}
	return nil
}

func (f *fakeStore) StartRun(ctx context.Context, shopID int64, startedAt string) (int64, error) {
	f.nextRunID++
	f.runs[f.nextRunID] = &runRecord{shopID: shopID, status: "running"}
	return f.nextRunID, nil
}

func (f *fakeStore) FinishRunFailed(ctx context.Context, runID int64, finishedAt string, errMsg string) error {
	if err := ctx.Err(); err != nil {
		return err // like the real store: a cancelled ctx writes nothing
	}
	f.runs[runID].status = "failed"
	f.runs[runID].err = errMsg
	return nil
}

func (f *fakeStore) LastSuccessfulRunSetsFound(ctx context.Context, shopID int64) (int, bool, error) {
	var best *runRecord
	var bestID int64
	for id, r := range f.runs {
		if r.shopID == shopID && r.status == "success" {
			if best == nil || id > bestID {
				best = r
				bestID = id
			}
		}
	}
	if best == nil {
		return 0, false, nil
	}
	return best.setsFound, true, nil
}

// ApplyRun mirrors store.Store.ApplyRun's observable behavior (upsert +
// price history + deactivate + finish-success) without real transactions —
// fine for a fake, since these tests only assert on the end state.
func (f *fakeStore) ApplyRun(ctx context.Context, shopID, runID int64, sets []scraper.ScrapedSet, now string, rates fx.Rates) error {
	f.appliedRates = rates
	seenIDs := make([]string, 0, len(sets))
	for _, sc := range sets {
		f.upsertCalls++
		id, ok := f.setIDByExtID[sc.ExternalID]
		if !ok {
			f.nextSetID++
			id = f.nextSetID
			f.setIDByExtID[sc.ExternalID] = id
		}
		if sc.EAN != "" || f.eans[sc.ExternalID] == "" {
			f.eans[sc.ExternalID] = sc.EAN // an empty listing barcode keeps the stored one
		}
		f.priceHistory = append(f.priceHistory, priceRecord{setID: id, runID: runID, priceCents: sc.PriceCents, availability: sc.Availability})
		seenIDs = append(seenIDs, sc.ExternalID)
	}
	f.deactivateCalls = append(f.deactivateCalls, seenIDs)
	f.runs[runID].status = "success"
	f.runs[runID].setsFound = len(sets)
	return nil
}

// --- fakeScraper ---

type fakeScraper struct {
	sets []scraper.ScrapedSet
	err  error
}

func (f *fakeScraper) ShopSlug() string { return "fake" }
func (f *fakeScraper) ShopName() string { return "Fake" }
func (f *fakeScraper) BaseURL() string  { return "https://example.com" }
func (f *fakeScraper) FetchAll(ctx context.Context) ([]scraper.ScrapedSet, error) {
	return f.sets, f.err
}

// fakeLookupScraper is a fakeScraper that also implements
// scraper.BarcodeLookup, serving barcodes from a map.
type fakeLookupScraper struct {
	fakeScraper
	barcodes map[string]string // external id -> barcode; missing = none
	err      error
	lookedUp []string
	// afterLookup, if set, runs after each lookup with the running count,
	// e.g. to cancel the run partway through.
	afterLookup func(n int)
}

func (f *fakeLookupScraper) LookupEAN(ctx context.Context, set scraper.ScrapedSet) (string, error) {
	f.lookedUp = append(f.lookedUp, set.ExternalID)
	if f.afterLookup != nil {
		defer f.afterLookup(len(f.lookedUp))
	}
	if f.err != nil {
		return "", f.err
	}
	return f.barcodes[set.ExternalID], nil
}

func mkSets(n int) []scraper.ScrapedSet {
	sets := make([]scraper.ScrapedSet, n)
	for i := range sets {
		sets[i] = scraper.ScrapedSet{
			ExternalID: fmt.Sprintf("id-%d", i),
			URL:        fmt.Sprintf("https://example.com/%d.html", i),
			Name:       fmt.Sprintf("Set %d", i),
			Grade:      "MG",
			PriceCents: 1000 + i,
			Currency:   "EUR",
		}
	}
	return sets
}

func TestRun_Success(t *testing.T) {
	db := newFakeStore()
	shop := store.Shop{ID: 1, Slug: "fake"}
	sc := &fakeScraper{sets: mkSets(3)}

	if err := Run(context.Background(), db, shop, sc, discardLogger(), Options{}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(db.priceHistory) != 3 {
		t.Errorf("got %d price_history rows, want 3", len(db.priceHistory))
	}
	if len(db.deactivateCalls) != 1 || len(db.deactivateCalls[0]) != 3 {
		t.Errorf("DeactivateMissing called with %v, want one call with 3 ids", db.deactivateCalls)
	}
	r := db.runs[1]
	if r.status != "success" || r.setsFound != 3 {
		t.Errorf("run record = %+v, want status=success setsFound=3", r)
	}
}

func TestRun_FetchErrorDoesNotTouchSets(t *testing.T) {
	db := newFakeStore()
	shop := store.Shop{ID: 1, Slug: "fake"}
	sc := &fakeScraper{err: errors.New("boom")}

	if err := Run(context.Background(), db, shop, sc, discardLogger(), Options{}); err == nil {
		t.Fatal("expected error, got nil")
	}

	if db.upsertCalls != 0 {
		t.Errorf("UpsertSet called %d times, want 0", db.upsertCalls)
	}
	if len(db.deactivateCalls) != 0 {
		t.Errorf("DeactivateMissing called %d times, want 0", len(db.deactivateCalls))
	}
	r := db.runs[1]
	if r.status != "failed" || r.err == "" {
		t.Errorf("run record = %+v, want status=failed with error message", r)
	}
}

// cancelFetchScraper cancels the run's context while fetching, as a run
// timeout or SIGTERM mid-scrape would, and fails with the context's error.
type cancelFetchScraper struct {
	fakeScraper
	cancel context.CancelFunc
}

func (f *cancelFetchScraper) FetchAll(ctx context.Context) ([]scraper.ScrapedSet, error) {
	f.cancel()
	return nil, ctx.Err()
}

// A run cut short by its context must still be recorded as failed, not
// left "running" until report decides hours later that it is stuck.
func TestRun_CancelledRunIsRecordedAsFailed(t *testing.T) {
	db := newFakeStore()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sc := &cancelFetchScraper{cancel: cancel}

	err := Run(ctx, db, store.Shop{ID: 1, Slug: "fake"}, sc, discardLogger(), Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if r := db.runs[1]; r.status != "failed" || r.err == "" {
		t.Errorf("run record = %+v, want status=failed with error message", r)
	}
}

// A run returning far fewer sets than the previous one must fail instead
// of being treated as a mass removal — and must not touch sets at all.
func TestRun_SanityGuardPreventsMassRemoval(t *testing.T) {
	db := newFakeStore()
	shop := store.Shop{ID: 1, Slug: "fake"}

	// Seed a healthy baseline run with 100 sets.
	baseline := &fakeScraper{sets: mkSets(100)}
	if err := Run(context.Background(), db, shop, baseline, discardLogger(), Options{}); err != nil {
		t.Fatalf("baseline Run: %v", err)
	}
	if len(db.deactivateCalls) != 1 {
		t.Fatalf("expected 1 deactivate call after baseline, got %d", len(db.deactivateCalls))
	}

	// A broken scraper suddenly returns only 10 sets (< 50% of 100).
	broken := &fakeScraper{sets: mkSets(10)}
	err := Run(context.Background(), db, shop, broken, discardLogger(), Options{})
	if err == nil {
		t.Fatal("expected sanity guard error, got nil")
	}

	// No second deactivate call means the guard short-circuited before
	// touching any sets from the baseline run.
	if len(db.deactivateCalls) != 1 {
		t.Errorf("DeactivateMissing called %d times total, want still 1", len(db.deactivateCalls))
	}
	r := db.runs[2]
	if r.status != "failed" {
		t.Errorf("second run status = %q, want failed", r.status)
	}
}

// Options{Force: true} lets through a run the guard would otherwise refuse.
func TestRun_ForceBypassesSanityGuard(t *testing.T) {
	db := newFakeStore()
	shop := store.Shop{ID: 1, Slug: "fake"}

	baseline := &fakeScraper{sets: mkSets(100)}
	if err := Run(context.Background(), db, shop, baseline, discardLogger(), Options{}); err != nil {
		t.Fatalf("baseline Run: %v", err)
	}

	broken := &fakeScraper{sets: mkSets(10)}
	if err := Run(context.Background(), db, shop, broken, discardLogger(), Options{Force: true}); err != nil {
		t.Fatalf("forced Run: %v", err)
	}

	if len(db.deactivateCalls) != 2 {
		t.Errorf("DeactivateMissing called %d times, want 2 (guard bypassed, so this run applied normally)", len(db.deactivateCalls))
	}
	r := db.runs[2]
	if r.status != "success" || r.setsFound != 10 {
		t.Errorf("forced run record = %+v, want status=success setsFound=10", r)
	}
}

// Accessories, figures and other product lines are not tracked: they never
// reach the store, and the recorded set count excludes them.
func TestRun_SkipsNonKits(t *testing.T) {
	db := newFakeStore()
	shop := store.Shop{ID: 1, Slug: "fake"}
	sets := mkSets(2)
	sets = append(sets,
		scraper.ScrapedSet{ExternalID: "base", Name: "PG Action Base (Black)", Grade: "PG", PriceCents: 1500, Currency: "EUR"},
		scraper.ScrapedSet{ExternalID: "fig", Name: "Figure-Rise Standard – Avatar Fumina", Grade: "HG", PriceCents: 2500, Currency: "EUR"},
		scraper.ScrapedSet{ExternalID: "jabber", Name: "HG Type89 Base Jabber 1/144", Grade: "HG", PriceCents: 2000, Currency: "EUR"},
	)

	if err := Run(context.Background(), db, shop, &fakeScraper{sets: sets}, discardLogger(), Options{}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if db.upsertCalls != 3 {
		t.Errorf("upserted %d sets, want 3 (2 kits + Base Jabber; Action Base and Figure-Rise dropped)", db.upsertCalls)
	}
	if _, ok := db.setIDByExtID["base"]; ok {
		t.Error("Action Base was stored")
	}
	if db.runs[1].setsFound != 3 {
		t.Errorf("sets_found = %d, want 3", db.runs[1].setsFound)
	}
}

func TestRun_BarcodeLookup(t *testing.T) {
	db := newFakeStore()
	shop := store.Shop{ID: 1, Slug: "fake"}
	sets := mkSets(5)
	sets[0].EAN = "listed" // the listing already has one: no lookup
	sc := &fakeLookupScraper{fakeScraper: fakeScraper{sets: sets}, barcodes: map[string]string{"id-1": "4573102638236", "id-2": "4573102579508"}}

	if err := Run(context.Background(), db, shop, sc, discardLogger(), Options{}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := fmt.Sprint(sc.lookedUp); got != "[id-1 id-2 id-3 id-4]" {
		t.Errorf("looked up %s, want [id-1 id-2 id-3 id-4]", got)
	}
	if db.eans["id-0"] != "listed" || db.eans["id-1"] != "4573102638236" || db.eans["id-2"] != "4573102579508" || db.eans["id-3"] != "" {
		t.Errorf("applied EANs = %v", db.eans)
	}
	if len(db.recordCalls) != 1 || len(db.recordCalls[0]) != 4 {
		t.Errorf("RecordEANLookups calls = %v, want one with the 4 looked-up ids", db.recordCalls)
	}

	// Second run: found barcodes are reused from the store (not wiped by
	// the listing's empty one), and recently checked sets aren't fetched.
	sc.lookedUp = nil
	if err := Run(context.Background(), db, shop, sc, discardLogger(), Options{}); err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	if len(sc.lookedUp) != 0 {
		t.Errorf("second run looked up %v, want nothing", sc.lookedUp)
	}
	if db.eans["id-1"] != "4573102638236" {
		t.Errorf("stored EAN not kept on second run: %v", db.eans)
	}

	// A check older than eanRecheckAfter is due again.
	db.eanChecks["id-3"] = store.EANCheck{CheckedAt: time.Now().UTC().Add(-eanRecheckAfter - time.Hour).Format(time.RFC3339)}
	if err := Run(context.Background(), db, shop, sc, discardLogger(), Options{}); err != nil {
		t.Fatalf("Run 3: %v", err)
	}
	if got := fmt.Sprint(sc.lookedUp); got != "[id-3]" {
		t.Errorf("third run looked up %s, want [id-3]", got)
	}
}

// Lookups failing must not fail the collect, must stop after a few in a
// row, and must leave the sets unmarked so they're retried next run.
func TestRun_BarcodeLookupFailuresAreNotFatal(t *testing.T) {
	db := newFakeStore()
	sc := &fakeLookupScraper{fakeScraper: fakeScraper{sets: mkSets(10)}, err: errors.New("503")}
	if err := Run(context.Background(), db, store.Shop{ID: 1, Slug: "fake"}, sc, discardLogger(), Options{}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(sc.lookedUp) != maxEANLookupFailures {
		t.Errorf("attempted %d lookups, want %d before giving up", len(sc.lookedUp), maxEANLookupFailures)
	}
	if len(db.recordCalls) != 0 {
		t.Errorf("RecordEANLookups called %v, want not at all", db.recordCalls)
	}
	if db.runs[1].status != "success" {
		t.Errorf("run status = %s, want success", db.runs[1].status)
	}
}

// A long backfill saves as it goes, not all at the end.
func TestRun_BarcodeLookupsAreSavedInBatches(t *testing.T) {
	db := newFakeStore()
	sc := &fakeLookupScraper{fakeScraper: fakeScraper{sets: mkSets(60)}}
	if err := Run(context.Background(), db, store.Shop{ID: 1, Slug: "fake"}, sc, discardLogger(), Options{}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var sizes []int
	for _, c := range db.recordCalls {
		sizes = append(sizes, len(c))
	}
	if fmt.Sprint(sizes) != fmt.Sprint([]int{eanFlushEvery, eanFlushEvery, 60 - 2*eanFlushEvery}) {
		t.Errorf("saved in batches of %v, want [%d %d %d]", sizes, eanFlushEvery, eanFlushEvery, 60-2*eanFlushEvery)
	}
}

// A run cut short mid-backfill (timeout, signal) keeps the run and the
// lookups it finished, and the next run resumes with only the rest.
func TestRun_InterruptedBackfillKeepsProgressAndResumes(t *testing.T) {
	db := newFakeStore()
	shop := store.Shop{ID: 1, Slug: "fake"}
	barcodes := map[string]string{}
	for i := 0; i < 40; i++ {
		barcodes[fmt.Sprintf("id-%d", i)] = fmt.Sprintf("45731026%05d", i)
	}
	sc := &fakeLookupScraper{fakeScraper: fakeScraper{sets: mkSets(40)}, barcodes: barcodes}

	ctx, cancel := context.WithCancel(context.Background())
	sc.afterLookup = func(n int) {
		if n == 30 {
			cancel() // e.g. the run timeout fires
		}
	}
	if err := Run(ctx, db, shop, sc, discardLogger(), Options{}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if db.runs[1].status != "success" {
		t.Fatalf("run status = %s, want success (the run was saved before the backfill)", db.runs[1].status)
	}
	if len(sc.lookedUp) != 30 {
		t.Fatalf("looked up %d sets before cancel, want 30", len(sc.lookedUp))
	}
	// All 30 are saved, including the 5 past the last full batch.
	for i := 0; i < 30; i++ {
		if got := db.eans[fmt.Sprintf("id-%d", i)]; got == "" {
			t.Fatalf("id-%d lost: eans = %v", i, db.eans)
		}
	}

	sc.lookedUp, sc.afterLookup = nil, nil
	if err := Run(context.Background(), db, shop, sc, discardLogger(), Options{}); err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	if len(sc.lookedUp) != 10 || sc.lookedUp[0] != "id-30" {
		t.Errorf("resume looked up %v, want only id-30..id-39", sc.lookedUp)
	}
}

func TestRun_ConvertsPricesWithTheRunsRates(t *testing.T) {
	db := newFakeStore()
	shop := store.Shop{ID: 1, Slug: "fake"}
	sc := &fakeScraper{sets: []scraper.ScrapedSet{{ExternalID: "1", Name: "MG Kit", Grade: "MG", PriceCents: 1000, Currency: "USD"}}}
	rates := fx.Rates{"USD": 0.9}
	if err := Run(context.Background(), db, shop, sc, discardLogger(), Options{Rates: rates}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if db.appliedRates["USD"] != 0.9 {
		t.Errorf("ApplyRun got rates %v, want the run's rates", db.appliedRates)
	}
}
