package cct

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	capetown "github.com/richardwooding/capetown-opendata"
	arcgis "github.com/richardwooding/go-arcgis"
)

const countBody = `{"count":7}`

// folderServer serves a fake ArcGIS REST folder: every request gets status
// (with body when 200) and is counted.
func folderServer(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if status != http.StatusOK {
			http.Error(w, "<html><body><b>Http/1.1 Service Unavailable</b></body> </html>", status)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func failoverClient(t *testing.T, primary, fallback *httptest.Server) *Client {
	t.Helper()
	c := New(Options{
		ServerFolder:   primary.URL + "/Theme_Based",
		FallbackFolder: fallback.URL + "/Theme_Based",
		HTTPClient:     primary.Client(),
		MaxRetries:     1,
		RetryBackoff:   time.Millisecond,
	})
	t.Cleanup(c.Close)
	return c
}

func TestFailoverOnPrimaryOutage(t *testing.T) {
	primary, _ := folderServer(t, http.StatusServiceUnavailable, "")
	fallback, fbHits := folderServer(t, http.StatusOK, countBody)
	c := failoverClient(t, primary, fallback)

	n, err := c.Count(context.Background(), capetown.ServiceWards, arcgis.QueryParams{LayerID: capetown.LayerWards})
	if err != nil {
		t.Fatalf("Count should be answered by the fallback: %v", err)
	}
	if n != 7 || fbHits.Load() != 1 {
		t.Fatalf("want 7 from one fallback hit, got %d (%d hits)", n, fbHits.Load())
	}
	if c.FailoverNote() == "" {
		t.Error("FailoverNote should report the active failover")
	}
}

func TestNoFailoverOnClientError(t *testing.T) {
	primary, _ := folderServer(t, http.StatusBadRequest, "")
	fallback, fbHits := folderServer(t, http.StatusOK, countBody)
	c := failoverClient(t, primary, fallback)

	if _, err := c.Count(context.Background(), capetown.ServiceWards, arcgis.QueryParams{LayerID: 6}); err == nil {
		t.Fatal("a 400 from the primary should surface as an error")
	}
	if fbHits.Load() != 0 {
		t.Fatalf("a 400 must not fail over, fallback got %d hits", fbHits.Load())
	}
	if c.FailoverNote() != "" {
		t.Error("a 400 must not open the breaker")
	}
}

func TestBreakerSkipsPrimary(t *testing.T) {
	primary, pHits := folderServer(t, http.StatusServiceUnavailable, "")
	fallback, _ := folderServer(t, http.StatusOK, countBody)
	c := failoverClient(t, primary, fallback)
	ctx := context.Background()

	if _, err := c.Count(ctx, capetown.ServiceWards, arcgis.QueryParams{LayerID: 6}); err != nil {
		t.Fatal(err)
	}
	before := pHits.Load()
	if _, err := c.Count(ctx, capetown.ServiceWards, arcgis.QueryParams{LayerID: 3}); err != nil {
		t.Fatal(err)
	}
	if pHits.Load() != before {
		t.Fatalf("breaker open: primary should be skipped, got %d more hits", pHits.Load()-before)
	}

	// Once the cooldown passes the primary is tried again.
	c.now = func() time.Time { return time.Now().Add(breakerCooldown + time.Second) }
	if _, err := c.Count(ctx, capetown.ServiceWards, arcgis.QueryParams{LayerID: 1}); err != nil {
		t.Fatal(err)
	}
	if pHits.Load() == before {
		t.Fatal("after the cooldown the primary should be retried")
	}
}

func TestFailoverBothDown(t *testing.T) {
	primary, _ := folderServer(t, http.StatusServiceUnavailable, "")
	fallback, _ := folderServer(t, http.StatusOK, `{"error":{"code":500,"message":"Error handling service request :Server object extension 'featureserver' not found.","details":[]}}`)
	c := failoverClient(t, primary, fallback)

	_, err := c.Count(context.Background(), capetown.ServiceLoadShedding, arcgis.QueryParams{LayerID: 13})
	var fe *FailoverError
	if !errors.As(err, &fe) {
		t.Fatalf("want a FailoverError, got %v", err)
	}
	if fe.PrimaryErr == nil || !strings.Contains(err.Error(), "not published there as a feature service") {
		t.Fatalf("message should name both failures, got %q", err)
	}
}

func TestHubServiceNeverFailsOver(t *testing.T) {
	data, _ := folderServer(t, http.StatusServiceUnavailable, "")
	portal := stubPortal(t, data.URL+"/FeatureServer", "Service Requests")
	fallback, fbHits := folderServer(t, http.StatusOK, countBody)
	c := New(Options{
		ServerFolder:   data.URL + "/Theme_Based",
		FallbackFolder: fallback.URL + "/Theme_Based",
		PortalURL:      portal.URL,
		HTTPClient:     data.Client(),
		MaxRetries:     -1,
	})
	t.Cleanup(c.Close)

	if _, err := c.Count(context.Background(), capetown.ServiceServiceRequests, arcgis.QueryParams{LayerID: 0}); err == nil {
		t.Fatal("expected the hub service's 503 to surface")
	}
	if fbHits.Load() != 0 {
		t.Fatalf("ArcGIS Online datasets must not fail over, fallback got %d hits", fbHits.Load())
	}
}

func TestFallbackFolderDefaults(t *testing.T) {
	cases := []struct {
		name    string
		opts    Options
		primary string
		want    string
	}{
		{"esapqa defaults to citymaps", Options{}, capetown.FolderESAPQA, capetown.FolderCityMaps},
		{"citymaps has no default", Options{}, capetown.FolderCityMaps, ""},
		{"BaseURL disables", Options{BaseURL: "http://x"}, capetown.FolderESAPQA, ""},
		{"explicit", Options{FallbackFolder: "https://a/rest/services/"}, "https://b/rest/services", "https://a/rest/services"},
		{"same as primary", Options{FallbackFolder: capetown.FolderESAPQA}, capetown.FolderESAPQA, ""},
	}
	for _, tc := range cases {
		if got := fallbackFolder(tc.opts, tc.primary); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFallbackRejectionPassesThrough(t *testing.T) {
	primary, _ := folderServer(t, http.StatusServiceUnavailable, "")
	fallback, _ := folderServer(t, http.StatusOK, `{"error":{"code":400,"message":"Unable to complete operation.","details":["Unable to perform query operation."]}}`)
	c := failoverClient(t, primary, fallback)

	for range 2 { // once via the primary failing, once with the breaker open
		_, err := c.Count(context.Background(), capetown.ServiceWards, arcgis.QueryParams{LayerID: 6, Where: "nope = 1"})
		var fe *FailoverError
		if err == nil || errors.As(err, &fe) {
			t.Fatalf("a 400 from the fallback is the caller's answer, not an outage; got %v", err)
		}
	}
}
