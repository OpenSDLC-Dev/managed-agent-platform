package tavily_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/webtool"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/webtool/tavily"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/webtool/webtooltest"
)

// renderHits builds the Tavily /search response body for the contract suite.
func renderHits(hits []webtool.SearchResult) (string, string) {
	type hit struct {
		Title   string `json:"title"`
		URL     string `json:"url"`
		Content string `json:"content"`
	}
	out := struct {
		Results []hit `json:"results"`
	}{Results: []hit{}}
	for _, h := range hits {
		out.Results = append(out.Results, hit(h))
	}
	body, err := json.Marshal(out)
	if err != nil {
		panic(err)
	}
	return string(body), "application/json"
}

func TestSearcherContract(t *testing.T) {
	webtooltest.RunSearcherContract(t, webtooltest.SearcherBackend{
		New: func(baseURL, key string) webtool.Searcher {
			return tavily.New(baseURL, key)
		},
		Render: renderHits,
	})
}

func TestSearchRequestShape(t *testing.T) {
	var (
		method, path, auth, ct string
		body                   map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		auth, ct = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decoding request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"results":[]}`))
	}))
	t.Cleanup(srv.Close)

	// The trailing slash on the base URL must not double up in the path.
	if _, err := tavily.New(srv.URL+"/", "tvly-k1").Search(context.Background(), webtool.SearchRequest{Query: "how do magnets work"}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if method != http.MethodPost || path != "/search" {
		t.Errorf("request = %s %s, want POST /search", method, path)
	}
	if auth != "Bearer tvly-k1" {
		t.Errorf("Authorization = %q, want Bearer tvly-k1", auth)
	}
	if !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if body["query"] != "how do magnets work" {
		t.Errorf("query = %v, want the search query", body["query"])
	}
	if body["max_results"] != float64(tavily.MaxResults) {
		t.Errorf("max_results = %v, want %d", body["max_results"], tavily.MaxResults)
	}
}

func TestSearchCapsTheHitCount(t *testing.T) {
	// max_results is a request; a backend answering with more must not have
	// its word taken for the bounded result size.
	var over []webtool.SearchResult
	for i := 0; i < tavily.MaxResults+2; i++ {
		over = append(over, webtool.SearchResult{Title: "t", URL: "https://a.example/", Content: "c"})
	}
	body, ct := renderHits(over)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ct)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	hits, err := tavily.New(srv.URL, "k").Search(context.Background(), webtool.SearchRequest{Query: "q"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != tavily.MaxResults {
		t.Errorf("len(hits) = %d, want capped at %d", len(hits), tavily.MaxResults)
	}
}

func TestSearchRejectsMalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("not json"))
	}))
	t.Cleanup(srv.Close)
	if _, err := tavily.New(srv.URL, "k").Search(context.Background(), webtool.SearchRequest{Query: "q"}); err == nil {
		t.Fatal("a malformed response body did not surface as an error")
	}
}

func TestDefaultBaseURL(t *testing.T) {
	if tavily.DefaultBaseURL != "https://api.tavily.com" {
		t.Errorf("DefaultBaseURL = %q", tavily.DefaultBaseURL)
	}
}

func TestSearchRejectsUnusableBaseURL(t *testing.T) {
	if _, err := tavily.New(":not-a-url", "k").Search(context.Background(), webtool.SearchRequest{Query: "q"}); err == nil {
		t.Fatal("an unusable base URL did not surface as an error")
	}
}

func TestSearchDoesNotFollowRedirects(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	if _, err := tavily.New(srv.URL, "k").Search(context.Background(), webtool.SearchRequest{Query: "q"}); err == nil {
		t.Fatal("Search followed a redirect to success, want an HTTP error")
	}
	if hits != 1 {
		t.Errorf("backend requests = %d, want 1 (the redirect not followed)", hits)
	}
}

func TestSearchCountryPreference(t *testing.T) {
	for code, country := range map[string]string{"US": "united states", "CN": "china", "GB": "united kingdom", "KR": "south korea", "CZ": "czech republic", "AQ": "", "ZZ": "", "": ""} {
		t.Run(code, func(t *testing.T) {
			const q = "where is Test City?"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req map[string]any
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				if req["query"] != q || req["max_results"] != float64(tavily.MaxResults) {
					t.Errorf("search request = %v", req)
				}
				delete(req, "query")
				delete(req, "max_results")
				if country != "" {
					if req["country"] != country {
						t.Errorf("preference = %v, want %q", req, country)
					}
					delete(req, "country")
				}
				if len(req) != 0 {
					t.Errorf("unexpected provider parameters: %v", req)
				}
				w.Write([]byte(`{"results":[]}`))
			}))
			defer srv.Close()
			if _, err := tavily.New(srv.URL, "k").Search(t.Context(), webtool.SearchRequest{Query: q, Country: code}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
