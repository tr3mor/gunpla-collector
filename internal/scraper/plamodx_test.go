package scraper

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPlamoDX_FetchAll(t *testing.T) {
	mux := http.NewServeMux()

	mux.HandleFunc("/wp-json/wc/store/v1/products", func(w http.ResponseWriter, r *http.Request) {
		cat := r.URL.Query().Get("category")
		page := r.URL.Query().Get("page")
		switch {
		case cat == "master-grade-mg" && page == "1":
			w.Write([]byte(`[
				{"id": 101, "name": "MG One", "permalink": "https://plamodx.nl/product/mg-one/", "sku": "sku-101", "is_in_stock": true, "prices": {"price": "9200", "currency_minor_unit": 2}},
				{"id": 102, "name": "MG Two", "permalink": "https://plamodx.nl/product/mg-two/", "sku": "", "is_in_stock": false, "prices": {"price": "5499", "currency_minor_unit": 2}}
			]`))
		case cat == "high-grade-hg" && page == "1":
			w.Write([]byte(`[
				{"id": 201, "name": "HG &#8211; One", "permalink": "https://plamodx.nl/product/hg-one/", "sku": "", "is_in_stock": true, "prices": {"price": "1999", "currency_minor_unit": 2}}
			]`))
		case cat == "third-party" && page == "1":
			w.Write([]byte(`[
				{"id": 401, "name": "[Pre-Order] SNAA Model &#8211; Iron Sickle Kay (ETA: 02-2027)", "permalink": "https://plamodx.nl/product/pre-order-snaa/", "sku": "", "is_in_stock": true, "prices": {"price": "8999", "currency_minor_unit": 2}},
				{"id": 402, "name": "Motor Nuclear &#8211; Lu Bu", "permalink": "https://plamodx.nl/product/lu-bu/", "sku": "", "is_in_stock": true, "prices": {"price": "7999", "currency_minor_unit": 2}},
				{"id": 201, "name": "HG &#8211; One", "permalink": "https://plamodx.nl/product/hg-one/", "sku": "", "is_in_stock": true, "prices": {"price": "1999", "currency_minor_unit": 2}}
			]`))
		case cat == "mgex" && page == "1":
			w.Write([]byte(`[
				{"id": 301, "name": "MGEX &#8211; Strike", "permalink": "https://plamodx.nl/product/mgex-strike/", "sku": "", "is_in_stock": true, "prices": {"price": "16499", "currency_minor_unit": 2}}
			]`))
		default:
			w.Write([]byte(`[]`))
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := &PlamoDX{
		fetcher: httpFetcher{httpClient: srv.Client(), userAgent: "test"},
		host:    srv.URL,
		baseURL: srv.URL + "/product-category/gunpla/",
	}

	sets, err := p.FetchAll(context.Background())
	if err != nil {
		t.Fatalf("FetchAll: %v", err)
	}
	if len(sets) != 6 {
		t.Fatalf("got %d sets, want 6", len(sets))
	}

	byID := map[string]ScrapedSet{}
	for _, s := range sets {
		byID[s.ExternalID] = s
	}

	one, ok := byID["101"]
	if !ok {
		t.Fatal("missing set 101")
	}
	if one.Name != "MG One" || one.Grade != "MG" || one.PriceCents != 9200 || one.Currency != "EUR" {
		t.Errorf("set 101 = %+v, unexpected fields", one)
	}
	if one.Availability != AvailabilityInStock {
		t.Errorf("set 101 expected in stock")
	}
	if one.URL != "https://plamodx.nl/product/mg-one/" {
		t.Errorf("set 101 URL = %q, unexpected", one.URL)
	}
	if one.SKU != "sku-101" {
		t.Errorf("set 101 SKU = %q, want sku-101", one.SKU)
	}

	two := byID["102"]
	if two.Availability != AvailabilityOutOfStock {
		t.Errorf("set 102 expected out of stock")
	}
	if two.PriceCents != 5499 {
		t.Errorf("set 102 price = %d, want 5499", two.PriceCents)
	}

	// MGEX lives in its own category but is filed as MG.
	if mgex := byID["301"]; mgex.Grade != "MG" || mgex.PriceCents != 16499 {
		t.Errorf("set 301 = %+v, want an MG-graded MGEX kit at 16499", mgex)
	}

	hgOne := byID["201"]
	if hgOne.Grade != "HG" {
		t.Errorf("set 201 grade = %q, want HG", hgOne.Grade)
	}
	if hgOne.Name != "HG – One" {
		t.Errorf("set 201 name = %q, want HTML entities decoded", hgOne.Name)
	}

	// Third-party kits have no grade; a pre-order is told by its name,
	// which loses the marker but keeps the ETA.
	if pre := byID["401"]; pre.Grade != "" || pre.Availability != AvailabilityPreorder || pre.Name != "SNAA Model – Iron Sickle Kay (ETA: 02-2027)" {
		t.Errorf("set 401 = %+v, want an ungraded pre-order without the marker", pre)
	}
	if kit := byID["402"]; kit.Grade != "" || kit.Availability != AvailabilityInStock {
		t.Errorf("set 402 = %+v, want an ungraded in-stock kit", kit)
	}
}

func TestPlamoDXAvailability(t *testing.T) {
	for _, tc := range []struct {
		in      string
		inStock bool
		name    string
		want    Availability
	}{
		{"MG – Zeta Gundam", true, "MG – Zeta Gundam", AvailabilityInStock},
		{"MG – Zeta Gundam", false, "MG – Zeta Gundam", AvailabilityOutOfStock},
		{"[Pre-Order] HG – Kit (ETA: 02-2027)", true, "HG – Kit (ETA: 02-2027)", AvailabilityPreorder},
		{"PRE-ORDER: HG – Kit", true, "HG – Kit", AvailabilityPreorder},
		{"Preorder HG – Kit", true, "HG – Kit", AvailabilityPreorder},
		{"HG – Kit (Pre-order)", true, "HG – Kit (Pre-order)", AvailabilityPreorder},
		// Sold out: still named as one, but it can't be ordered.
		{"[Pre-Order] HG – Kit", false, "HG – Kit", AvailabilityOutOfStock},
		// "eta" inside a word is not a marker.
		{"RG – Zeta Gundam", true, "RG – Zeta Gundam", AvailabilityInStock},
	} {
		name, got := plamodxAvailability(tc.in, tc.inStock)
		if name != tc.name || got != tc.want {
			t.Errorf("plamodxAvailability(%q, %v) = %q, %q; want %q, %q", tc.in, tc.inStock, name, got, tc.name, tc.want)
		}
	}
}

func TestPlamoDX_FetchAll_PaginatesUntilShortPage(t *testing.T) {
	mux := http.NewServeMux()

	mux.HandleFunc("/wp-json/wc/store/v1/products", func(w http.ResponseWriter, r *http.Request) {
		cat := r.URL.Query().Get("category")
		if cat != "master-grade-mg" {
			w.Write([]byte(`[]`))
			return
		}
		page := r.URL.Query().Get("page")
		perPage := r.URL.Query().Get("per_page")
		if perPage != fmt.Sprint(plamodxPageLimit) {
			t.Errorf("expected per_page=%d, got %q", plamodxPageLimit, perPage)
		}
		switch page {
		case "1":
			products := make([]string, plamodxPageLimit)
			for i := range products {
				products[i] = fmt.Sprintf(`{"id": %d, "name": "Kit %d", "permalink": "https://plamodx.nl/product/kit-%d/", "is_in_stock": true, "prices": {"price": "1000", "currency_minor_unit": 2}}`, i, i, i)
			}
			fmt.Fprintf(w, `[%s]`, strings.Join(products, ","))
		case "2":
			w.Write([]byte(`[{"id": 9999, "name": "Last Kit", "permalink": "https://plamodx.nl/product/last-kit/", "is_in_stock": true, "prices": {"price": "1000", "currency_minor_unit": 2}}]`))
		default:
			t.Errorf("unexpected page %q requested — should have stopped after the short page", page)
			w.Write([]byte(`[]`))
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := &PlamoDX{
		fetcher: httpFetcher{httpClient: srv.Client(), userAgent: "test"},
		host:    srv.URL,
		baseURL: srv.URL + "/product-category/gunpla/",
	}

	sets, err := p.FetchAll(context.Background())
	if err != nil {
		t.Fatalf("FetchAll: %v", err)
	}
	if len(sets) != plamodxPageLimit+1 {
		t.Fatalf("got %d sets, want %d", len(sets), plamodxPageLimit+1)
	}
}

func TestPlamoDX_FetchAll_NoProductsIsError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/wp-json/wc/store/v1/products", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[]`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := &PlamoDX{
		fetcher: httpFetcher{httpClient: srv.Client(), userAgent: "test"},
		host:    srv.URL,
		baseURL: srv.URL + "/product-category/gunpla/",
	}

	if _, err := p.FetchAll(context.Background()); err == nil {
		t.Fatal("expected error when no products found in any category, got nil")
	}
}

func TestPlamoDX_FetchAll_RejectsUnexpectedMinorUnit(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/wp-json/wc/store/v1/products", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("category") != "master-grade-mg" {
			w.Write([]byte(`[]`))
			return
		}
		w.Write([]byte(`[{"id": 1, "name": "Odd", "permalink": "https://plamodx.nl/product/odd/", "is_in_stock": true, "prices": {"price": "9200", "currency_minor_unit": 3}}]`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := &PlamoDX{
		fetcher: httpFetcher{httpClient: srv.Client(), userAgent: "test"},
		host:    srv.URL,
		baseURL: srv.URL + "/product-category/gunpla/",
	}

	if _, err := p.FetchAll(context.Background()); err == nil {
		t.Fatal("expected error for unsupported currency_minor_unit, got nil")
	}
}
