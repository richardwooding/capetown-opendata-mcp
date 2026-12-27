// Package cct is a thin, cache-aware wrapper around the go-arcgis client scoped
// to the City of Cape Town Open Data feature services. It centralises client
// construction, capped pagination, and response caching so the MCP tool layer
// can stay declarative.
//
// The City spreads its Open Data layers across several themed split services
// (ODP_SPLIT_*, see the capetown package), so every method takes the split
// service name to address; the wrapper keeps one underlying *arcgis.Client per
// service, built lazily.
package cct

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	capetown "github.com/richardwooding/capetown-opendata"
	arcgis "github.com/richardwooding/go-arcgis"

	"github.com/richardwooding/capetown-opendata-mcp/internal/cache"
)

const (
	defaultMaxRetries   = 2
	defaultRetryBackoff = 300 * time.Millisecond
	// breakerCooldown is how long the primary server is skipped after it
	// fails with an outage-class error, so an outage costs one retry ladder
	// rather than one per call.
	breakerCooldown = 5 * time.Minute
)

// Options configures a Client.
type Options struct {
	// Timeout bounds each HTTP request. Ignored when HTTPClient is set.
	Timeout time.Duration
	// Token is an optional ArcGIS token for authenticated services.
	Token string
	// CacheTTL is the lifetime of cached responses. Zero disables caching.
	CacheTTL time.Duration
	// CacheCapacity bounds the number of cached entries (0 = unbounded).
	CacheCapacity uint64
	// MaxRetries is the number of extra attempts for a transient failure
	// (timeout or HTTP 5xx). Zero uses a sensible default; negative disables
	// retries. The live City service has variable latency, so a couple of
	// retries smooths over transient hiccups.
	MaxRetries int
	// RetryBackoff is the base delay between retries (doubled each attempt).
	RetryBackoff time.Duration
	// HTTPClient overrides the default HTTP client (used by tests).
	HTTPClient *http.Client
	// BaseURL overrides the upstream endpoint for EVERY service (used by
	// tests to point all split services at a single test server). When empty,
	// each service resolves under ServerFolder.
	BaseURL string
	// PortalURL is where hub item IDs are resolved; empty means ArcGIS Online.
	PortalURL string
	// ServerFolder is the ArcGIS REST folder hosting the ODP_SPLIT services;
	// empty means capetown.BaseFolder. See ResolveServer.
	ServerFolder string
	// FallbackFolder is a second ArcGIS REST folder that serves the same
	// ODP_SPLIT services, tried when ServerFolder is unavailable (HTTP 5xx,
	// connection failure, timeout). Empty means citymaps when ServerFolder is
	// esapqa, and no fallback otherwise. It is never used for the ArcGIS
	// Online datasets or when BaseURL is set.
	FallbackFolder string
}

// Client wraps per-service *arcgis.Client instances behind a shared TTL cache.
type Client struct {
	newArc  func(service string) *arcgis.Client
	mu      sync.Mutex
	clients map[string]*arcgis.Client

	// newFallback builds the client for a service on the fallback folder; nil
	// when there is no fallback.
	newFallback func(service string) *arcgis.Client
	fallbacks   map[string]*arcgis.Client
	// primaryHost and fallbackHost name the two servers in messages.
	primaryHost, fallbackHost string
	// primaryDownUntil is set when the primary server last failed with an
	// outage-class error; until then calls go straight to the fallback.
	primaryDownUntil time.Time
	now              func() time.Time
	// items holds the hub item behind each ArcGIS Online service once its URL
	// has been resolved; absent when the portal lookup failed.
	items map[string]*arcgis.Item

	cache      *cache.Cache
	maxRetries int
	backoff    time.Duration
}

// New constructs a Client from Options.
func New(opts Options) *Client {
	var aopts []arcgis.ClientOption
	switch {
	case opts.HTTPClient != nil:
		aopts = append(aopts, arcgis.WithHTTPClient(opts.HTTPClient))
	case opts.Timeout > 0:
		aopts = append(aopts, arcgis.WithTimeout(opts.Timeout))
	}
	if t := usableToken(opts.Token); t != "" {
		aopts = append(aopts, arcgis.WithToken(t))
	}
	override := opts.BaseURL
	folder := opts.ServerFolder
	if folder == "" {
		folder = capetown.BaseFolder
	}
	// BaseURL points every service at one test server; it also skips the
	// portal unless a PortalURL stub is given, so unit tests stay offline.
	resolve := hubResolver(opts)
	if override != "" && opts.PortalURL == "" {
		resolve = func(string) (*arcgis.Item, bool) { return nil, false }
	}
	retries := opts.MaxRetries
	switch {
	case retries < 0:
		retries = 0
	case retries == 0:
		retries = defaultMaxRetries
	}
	backoff := opts.RetryBackoff
	if backoff <= 0 {
		backoff = defaultRetryBackoff
	}
	c := &Client{
		clients:    make(map[string]*arcgis.Client),
		fallbacks:  make(map[string]*arcgis.Client),
		now:        time.Now,
		items:      make(map[string]*arcgis.Item),
		cache:      cache.New(opts.CacheTTL, opts.CacheCapacity),
		maxRetries: retries,
		backoff:    backoff,
	}
	// newArc runs under c.mu (see arc), so it may write c.items directly.
	c.newArc = func(service string) *arcgis.Client {
		base := override
		if base == "" {
			base = capetown.ServiceURLIn(folder, service)
		}
		if item, ok := resolve(service); ok {
			c.items[service] = item
			if override == "" {
				base = item.URL
			}
		}
		return arcgis.NewClient(base, aopts...)
	}
	if fb := fallbackFolder(opts, folder); fb != "" {
		c.primaryHost, c.fallbackHost = hostOf(folder), hostOf(fb)
		c.newFallback = func(service string) *arcgis.Client {
			return arcgis.NewClient(capetown.ServiceURLIn(fb, service), aopts...)
		}
	}
	return c
}

// fallbackFolder picks the folder to fail over to: the configured one, or
// citymaps behind the default esapqa. A BaseURL override (tests pointing every
// service at one server) disables failover.
func fallbackFolder(opts Options, primary string) string {
	if opts.BaseURL != "" {
		return ""
	}
	fb := strings.TrimRight(opts.FallbackFolder, "/")
	if fb == "" && primary == capetown.FolderESAPQA {
		fb = capetown.FolderCityMaps
	}
	if fb == primary {
		return ""
	}
	return fb
}

// hostOf returns the host of a folder URL, or the URL itself if unparsable.
func hostOf(folder string) string {
	if u, err := url.Parse(folder); err == nil && u.Host != "" {
		return u.Host
	}
	return folder
}

// hubResolver looks up an ArcGIS Online dataset's hub item from its item ID,
// for its current URL and its title. The City republishes these under new
// date-stamped names, so the item ID outlives any URL. A failed lookup falls
// back to the known URL rather than blocking queries. The token is
// deliberately not forwarded: it belongs to the City's services, not to the
// public portal.
func hubResolver(opts Options) func(service string) (*arcgis.Item, bool) {
	portal := opts.PortalURL
	if portal == "" {
		portal = arcgis.ArcGISOnline
	}
	var popts []arcgis.ClientOption
	switch {
	case opts.HTTPClient != nil:
		popts = append(popts, arcgis.WithHTTPClient(opts.HTTPClient))
	case opts.Timeout > 0:
		popts = append(popts, arcgis.WithTimeout(opts.Timeout))
	}
	return func(service string) (*arcgis.Item, bool) {
		id, ok := capetown.HubItemID(service)
		if !ok {
			return nil, false
		}
		ctx, cancel := context.WithTimeout(context.Background(), hubLookupTimeout)
		defer cancel()
		item, err := arcgis.ItemInfo(ctx, portal, id, popts...)
		if err != nil || item.URL == "" {
			return nil, false
		}
		return item, true
	}
}

// HubItem returns the hub item behind an ArcGIS Online service, resolving it
// on first use, or nil for an ODP_SPLIT service or when the portal lookup
// failed.
func (c *Client) HubItem(service string) *arcgis.Item {
	if _, ok := capetown.HubItemID(service); !ok {
		return nil
	}
	c.arc(service)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.items[service]
}

const hubLookupTimeout = 10 * time.Second

// arc returns the (lazily built, cached) underlying client for a split service.
func (c *Client) arc(service string) *arcgis.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cl, ok := c.clients[service]; ok {
		return cl
	}
	cl := c.newArc(service)
	c.clients[service] = cl
	return cl
}

// retry runs fn, retrying transient failures up to c.maxRetries times with
// exponential backoff. It stops early if the context is done.
func (c *Client) retry(ctx context.Context, fn func() error) error {
	var err error
	delay := c.backoff
	for attempt := 0; ; attempt++ {
		if err = fn(); err == nil || ctx.Err() != nil {
			return err
		}
		if attempt >= c.maxRetries || !transient(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// fallback returns the fallback client for service, or nil when the service
// has none (no fallback folder, or an ArcGIS Online dataset).
func (c *Client) fallback(service string) *arcgis.Client {
	if c.newFallback == nil || service == "" {
		return nil
	}
	if _, hub := capetown.HubItemID(service); hub {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cl, ok := c.fallbacks[service]; ok {
		return cl
	}
	cl := c.newFallback(service)
	c.fallbacks[service] = cl
	return cl
}

// primaryDown reports whether the circuit breaker is skipping the primary.
func (c *Client) primaryDown() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now().Before(c.primaryDownUntil)
}

func (c *Client) markPrimaryDown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.primaryDownUntil = c.now().Add(breakerCooldown)
}

// call runs fn against service's client with retries, failing over to the
// fallback server when the primary is unavailable. While the breaker is open
// (the primary failed recently) the primary is skipped altogether, so an
// outage does not cost a full retry ladder on every call.
func (c *Client) call(ctx context.Context, service string, fn func(*arcgis.Client) error) error {
	fb := c.fallback(service)
	if fb == nil {
		return c.retry(ctx, func() error { return fn(c.arc(service)) })
	}
	if c.primaryDown() {
		err := c.retry(ctx, func() error { return fn(fb) })
		if err == nil || rejected(err) {
			return err
		}
		return &FailoverError{Service: service, Primary: c.primaryHost, Fallback: c.fallbackHost, FallbackErr: err}
	}
	err := c.retry(ctx, func() error { return fn(c.arc(service)) })
	if err == nil || ctx.Err() != nil || !unavailable(err) {
		return err
	}
	c.markPrimaryDown()
	ferr := c.retry(ctx, func() error { return fn(fb) })
	if ferr == nil || rejected(ferr) {
		return ferr
	}
	return &FailoverError{Service: service, Primary: c.primaryHost, Fallback: c.fallbackHost, PrimaryErr: err, FallbackErr: ferr}
}

// FailoverNote describes an active failover for the service_info listing, or
// "" when the primary server is answering.
func (c *Client) FailoverNote() string {
	if c.newFallback == nil || !c.primaryDown() {
		return ""
	}
	return c.primaryHost + " is unavailable, so the ODP_SPLIT services are being served from " + c.fallbackHost +
		"; splits it does not publish as feature services are listed as unavailable"
}

// FailoverError reports a split service that failed on the primary server and
// then on the fallback. PrimaryErr is nil when the primary was skipped because
// it failed recently.
type FailoverError struct {
	Service           string
	Primary, Fallback string
	PrimaryErr        error
	FallbackErr       error
}

func (e *FailoverError) Error() string {
	p := "recently failed with a server error"
	if e.PrimaryErr != nil {
		p = cleanErrMsg(e.PrimaryErr)
	}
	return e.Service + " is unavailable on " + e.Primary + " (" + p + ") and on the fallback " +
		e.Fallback + " (" + cleanErrMsg(e.FallbackErr) + ")"
}

// Unwrap exposes the primary error (or the fallback error when the primary
// was skipped) to errors.Is/As.
func (e *FailoverError) Unwrap() error {
	if e.PrimaryErr != nil {
		return e.PrimaryErr
	}
	return e.FallbackErr
}

// rejected reports whether err is the server refusing the request itself (a
// bad field or where clause), which is the caller's answer whichever server
// gave it.
func rejected(err error) bool {
	s := err.Error()
	return strings.Contains(s, "arcgis error 400") || strings.Contains(s, "HTTP 400")
}

// unavailable reports whether err means the server is down or unreachable, as
// opposed to rejecting the request: the cases worth failing over for.
func unavailable(err error) bool {
	if transient(err) {
		return true
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "connection refused") || strings.Contains(s, "no such host")
}

// transient reports whether err is worth retrying: a network timeout or an
// HTTP 5xx from the upstream. Deterministic errors (4xx, bad field/where) are
// not retried because they won't succeed on a second attempt.
func transient(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "HTTP 5") ||
		strings.Contains(s, "connection reset") ||
		strings.Contains(s, "Client.Timeout") ||
		strings.Contains(s, "context deadline exceeded")
}

// usableToken returns the ArcGIS token to use, or "" if it should be ignored.
// A blank, whitespace-only, or unsubstituted "${...}" placeholder (e.g. an MCP
// Bundle user_config value left empty) counts as no token.
func usableToken(tok string) string {
	t := strings.TrimSpace(tok)
	if strings.HasPrefix(t, "${") && strings.HasSuffix(t, "}") {
		return ""
	}
	return t
}

// Close releases background resources held by the client's cache.
func (c *Client) Close() { c.cache.Stop() }

// QueryLimit fetches up to limit features for p on the given split service,
// paginating as needed. The boolean return reports whether more features were
// available beyond the limit.
//
// ArcGIS only guarantees deterministic pagination when an orderByFields is
// supplied. To make paging safe, the layer's object-ID field is appended as a
// stable tiebreaker when one is available, and features are de-duplicated by
// object ID across pages so an unstable upstream order can't yield duplicates.
func (c *Client) QueryLimit(ctx context.Context, service string, p arcgis.QueryParams, limit int) ([]arcgis.Feature, bool, error) {
	oid := ""
	// A distinct query returns only the selected fields, so there is no object
	// ID to dedupe on, and esapqa rejects ordering by a field not returned.
	if !p.ReturnDistinctValues {
		oid = c.oidField(ctx, service, p.LayerID)
	}
	if oid != "" && !containsField(p.OrderByFields, oid) {
		p.OrderByFields = append(append([]string{}, p.OrderByFields...), oid)
	}

	var out []arcgis.Feature
	seen := make(map[any]struct{})
	more := false
	for {
		fs, err := c.queryPage(ctx, service, p)
		if err != nil {
			return nil, false, err
		}
		added := 0
		for _, f := range fs.Features {
			if oid != "" {
				if id, ok := f.Attrs()[oid]; ok {
					if _, dup := seen[id]; dup {
						continue
					}
					seen[id] = struct{}{}
				}
			}
			out = append(out, f)
			added++
		}
		if len(out) >= limit {
			more = fs.ExceededTransferLimit || len(out) > limit
			break
		}
		// Stop on the last page, an empty page, or a page that contributed
		// nothing new (the latter guards against a non-advancing upstream).
		if !fs.ExceededTransferLimit || len(fs.Features) == 0 || added == 0 {
			break
		}
		p.ResultOffset += len(fs.Features)
	}
	if len(out) > limit {
		out = out[:limit]
		more = true
	}
	return out, more, nil
}

// oidField returns the layer's object-ID field name, or "" if it can't be
// determined. The result is derived from the cached layer schema.
func (c *Client) oidField(ctx context.Context, service string, layerID int) string {
	info, err := c.LayerInfo(ctx, service, layerID)
	if err != nil {
		return ""
	}
	for _, f := range info.Fields {
		if f.Type == "esriFieldTypeOID" {
			return f.Name
		}
	}
	return ""
}

// containsField reports whether name appears as a column in an orderByFields
// list (ignoring any trailing ASC/DESC direction and case).
func containsField(fields []string, name string) bool {
	for _, f := range fields {
		col := f
		if i := strings.IndexByte(col, ' '); i >= 0 {
			col = col[:i]
		}
		if strings.EqualFold(col, name) {
			return true
		}
	}
	return false
}

// Count returns the number of features matching p on the given split service.
func (c *Client) Count(ctx context.Context, service string, p arcgis.QueryParams) (int, error) {
	return cache.Fetch(c.cache, cacheKey(service, "count", p), func() (int, error) {
		var n int
		err := c.call(ctx, service, func(a *arcgis.Client) error { var e error; n, e = a.QueryCount(ctx, p); return e })
		return n, err
	})
}

// ServiceInfo returns metadata for a single split feature service.
func (c *Client) ServiceInfo(ctx context.Context, service string) (*arcgis.ServiceInfo, error) {
	return cache.Fetch(c.cache, "service-info:"+service, func() (*arcgis.ServiceInfo, error) {
		var info *arcgis.ServiceInfo
		err := c.call(ctx, service, func(a *arcgis.Client) error { var e error; info, e = a.ServiceInfo(ctx); return e })
		return info, err
	})
}

// LayerInfo returns metadata for a single layer within a split service.
func (c *Client) LayerInfo(ctx context.Context, service string, layerID int) (*arcgis.LayerInfo, error) {
	return cache.Fetch(c.cache, cacheKey(service, "layer-info", arcgis.QueryParams{LayerID: layerID}), func() (*arcgis.LayerInfo, error) {
		var info *arcgis.LayerInfo
		err := c.call(ctx, service, func(a *arcgis.Client) error { var e error; info, e = a.LayerInfo(ctx, layerID); return e })
		return info, err
	})
}

// ServiceLayer identifies one layer or table within a split service.
type ServiceLayer struct {
	Service string `json:"service" jsonschema:"the service that hosts this layer (ODP_SPLIT_* or an ArcGIS Online table key such as SERVICE_REQUESTS); pass it to layer_info/query_layer"`
	ID      int    `json:"id" jsonschema:"the layer (or table) ID within its service"`
	Name    string `json:"name" jsonschema:"the layer's human-readable name"`
	IsTable bool   `json:"is_table,omitempty" jsonschema:"true when this is a non-spatial table rather than a feature layer"`
}

// UnavailableService records a split service that could not be listed (e.g. it
// is stopped or mid-restructure upstream).
type UnavailableService struct {
	Service string `json:"service" jsonschema:"the service that could not be listed"`
	Error   string `json:"error" jsonschema:"a short reason it was unavailable"`
}

// AggregatedServiceInfo is the merged layer listing across every split service.
type AggregatedServiceInfo struct {
	Layers      []ServiceLayer
	Unavailable []UnavailableService
}

// ServiceInfoAll lists every layer and table across all split services,
// tagging each with the service that hosts it. Services that cannot be listed
// are recorded in Unavailable rather than failing the whole call, so a single
// stopped split does not blind the caller to the rest of the portal.
func (c *Client) ServiceInfoAll(ctx context.Context) AggregatedServiceInfo {
	services := append(capetown.Services(), capetown.HubServices()...)
	type slot struct {
		layers  []ServiceLayer
		unavail *UnavailableService
	}
	slots := make([]slot, len(services))
	var wg sync.WaitGroup
	for i, svc := range services {
		wg.Add(1)
		go func(i int, svc string) {
			defer wg.Done()
			info, err := c.ServiceInfo(ctx, svc)
			if err != nil {
				slots[i].unavail = &UnavailableService{Service: svc, Error: cleanErrMsg(err)}
				return
			}
			for _, l := range info.Layers {
				slots[i].layers = append(slots[i].layers, ServiceLayer{Service: svc, ID: l.ID, Name: c.LayerLabel(svc, l.Name)})
			}
			for _, tb := range info.Tables {
				slots[i].layers = append(slots[i].layers, ServiceLayer{Service: svc, ID: tb.ID, Name: c.LayerLabel(svc, tb.Name), IsTable: true})
			}
		}(i, svc)
	}
	wg.Wait()

	var out AggregatedServiceInfo
	for _, s := range slots {
		out.Layers = append(out.Layers, s.layers...)
		if s.unavail != nil {
			out.Unavailable = append(out.Unavailable, *s.unavail)
		}
	}
	return out
}

// KnownService reports whether name is a split service or an ArcGIS Online dataset.
func KnownService(name string) bool {
	return slices.Contains(capetown.Services(), name) || slices.Contains(capetown.HubServices(), name)
}

// The upstream table names of the ArcGIS Online datasets embed the date of a
// past refresh, which misleads. The hub item's title is the City's own name
// for the data; these are the fallbacks when the portal cannot be reached.
var hubLabels = map[string]string{
	capetown.ServiceServiceRequests:        "Service Requests (2023 onwards)",
	capetown.ServiceServiceRequestsSpatial: "Service Requests (2023 onwards, geocoded points)",
	capetown.ServiceBuildingPlans:          "Building Plan Approvals (2014 onwards)",
	capetown.ServicePopulationEstimates:    "Population Estimates (Suburb Level)",
	capetown.ServiceTaxiFares:              "Minibus Taxi Fares (surveyed at ranks)",
}

// LayerLabel returns a readable name for a layer. ODP_SPLIT layers keep their
// upstream name; an ArcGIS Online table takes its hub item's title, or a
// built-in label when the portal is unavailable.
func (c *Client) LayerLabel(service, upstream string) string {
	fallback, ok := hubLabels[service]
	if !ok {
		return upstream
	}
	if item := c.HubItem(service); item != nil && strings.TrimSpace(item.Title) != "" {
		return strings.Join(strings.Fields(item.Title), " ")
	}
	return fallback
}

// Statistics runs one aggregate query; it bypasses QueryLimit because ArcGIS
// rejects the object-ID tiebreaker that QueryLimit appends to the ordering.
func (c *Client) Statistics(ctx context.Context, service string, p arcgis.QueryParams) (*arcgis.FeatureSet, error) {
	return c.queryPage(ctx, service, p)
}

// OIDField returns the layer's object-ID field name, or "" if unknown.
func (c *Client) OIDField(ctx context.Context, service string, layerID int) string {
	return c.oidField(ctx, service, layerID)
}

// cleanErrMsg collapses a raw upstream error (which may embed a large HTML body
// on a hard 5xx) to a short, human-readable summary.
func cleanErrMsg(err error) string {
	if fe, ok := errors.AsType[*FailoverError](err); ok {
		return fe.Error()
	}
	s := err.Error()
	if strings.Contains(s, "extension 'featureserver' not found") {
		return "not published there as a feature service"
	}
	if strings.Contains(s, "HTTP 5") || strings.Contains(s, "error 500") {
		return "upstream server error (HTTP 5xx); the service may be stopped or mid-restructure"
	}
	if strings.Contains(s, "<html") || strings.Contains(s, "<HTML") {
		return "upstream returned an error page (service may be unavailable)"
	}
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// queryPage runs a single cached page query against a split service.
func (c *Client) queryPage(ctx context.Context, service string, p arcgis.QueryParams) (*arcgis.FeatureSet, error) {
	return cache.Fetch(c.cache, cacheKey(service, "page", p), func() (*arcgis.FeatureSet, error) {
		var fs *arcgis.FeatureSet
		err := c.call(ctx, service, func(a *arcgis.Client) error { var e error; fs, e = a.Query(ctx, p); return e })
		return fs, err
	})
}

// cacheKey derives a stable cache key from a service, a prefix, and query params.
func cacheKey(service, prefix string, p arcgis.QueryParams) string {
	b, _ := json.Marshal(p)
	return prefix + ":" + service + ":" + string(b)
}
