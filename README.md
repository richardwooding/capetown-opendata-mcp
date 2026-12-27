# capetown-opendata-mcp

A comprehensive [Model Context Protocol](https://modelcontextprotocol.io) (MCP) server that
exposes the [City of Cape Town Open Data Portal](https://odp-cctegis.opendata.arcgis.com) to MCP
clients such as Claude Desktop, Claude Code, and any other MCP-compatible host.

It wraps [`capetown-opendata`](https://github.com/richardwooding/capetown-opendata) and
[`go-arcgis`](https://github.com/richardwooding/go-arcgis), turning the City's ArcGIS Feature
Service into a set of LLM-callable tools with discovery, a generic query escape hatch, spatial
and attribute filtering, and in-memory response caching.

**Website:** [richardwooding.github.io/capetown-opendata-mcp](https://richardwooding.github.io/capetown-opendata-mcp/)

## Tools

| Tool | Description |
| --- | --- |
| `load_shedding_blocks` | Load shedding block polygons (block geometry and ID). |
| `wards` | Municipal ward boundaries (ward name, year). |
| `land_parcels` | Cadastral land parcels (erven); optional `suburb` filter (case-insensitive). |
| `official_suburbs` | Official suburb boundary polygons; optional `suburb` lookup (case-insensitive). The shape behind suburb-level tables. |
| `taxi_routes` | Registered minibus taxi route lines (origin and destination names). |
| `water_quality` | Inland water quality sampling results (a non-spatial table), newest first. |
| `public_lighting` | Public street lighting assets. |
| `heritage_inventory` | Heritage inventory sites and features. |
| `service_requests` | Citizen service requests since 2023 (about 4.5 million rows, a non-spatial table on ArcGIS Online), most recently loaded first. |
| `service_requests_spatial` | The geocoded subset of service requests as points (about 3.3 million rows on ArcGIS Online); takes `bbox` and `polygon`. |
| `building_plan_approvals` | Building plan applications since 2014 (a non-spatial table on ArcGIS Online), newest submission first. |
| `population_estimates` | Modelled population and household estimates per official suburb (a non-spatial table on ArcGIS Online); optional `suburb` lookup. |
| `taxi_fares` | Minibus taxi fares surveyed at ranks per origin–destination pair (a non-spatial table on ArcGIS Online), newest survey first; optional `origin_rank` filter. |
| `query_layer` | Generic query over any layer by `service` + `layer_id` (where/fields/order/bbox/count-only). |
| `field_values` | List the distinct values of a field on a layer (`service` + `layer_id`); discover valid filter values. |
| `service_info` | List every layer/table across all split services, each tagged with its host service; `name_contains` filters the listing. |
| `layer_info` | Describe a layer's fields, geometry type, and page size (`service` + `layer_id`); for ArcGIS Online tables also the data's date range and the City's hub item (`source`). |
| `summarize_layer` | Server-side counts, sums, averages, minimums and maximums over any layer, optionally grouped (`service` + `layer_id`, `group_by`, `statistics`, `where`). |

Every feature-returning tool accepts a shared set of filters: `limit` (default 25, max 2000),
`cursor` (see **Paging** below), `where` (extra SQL
filter, AND-combined), `fields` (only these columns), `omit_nulls` (default `true`: drop null and
empty values), and `use_aliases` (rename raw column names to their human-readable aliases). The
spatial tools also take `bbox` (`[minLon, minLat, maxLon, maxLat]` in WGS84), `polygon` (rings
`[[[lon,lat],…],…]` in WGS84), `include_geometry` (default `false`) and `geometry_detail`:
`simplified` (default; generalised server-side to about 5 m), `full`, or `centroid` (one point per
feature, the smallest option for plotting many features on a map). Spatial filters are sent as
WGS84 (`inSR=4326`), so they work against layers stored in any projection.

**Response size.** Results are kept small enough for MCP clients' tool-output limits. Rows drop
null values and the geometry-derived `Shape__*` columns by default, and geometry coordinates are
rounded to 6 decimal places (about 10 cm). Each response is capped by a token budget, 8,000 by
default. A page cut short by the budget sets `exceeded_limit` and `next_cursor`, and its `note`
says how many rows came back and how to get more per call: select fewer `fields`, use
`geometry_detail: "centroid"`, or raise the budget with `--max-response-tokens`
(`CAPETOWN_MCP_MAX_RESPONSE_TOKENS`, or "Max response tokens" in Claude Desktop's settings) if your
client accepts larger tool results. For example, mapping 594 heritage sites takes four calls as
centroids at the default budget, or two at 20,000 tokens.

**Paging.** When more rows exist, a response carries `next_cursor`. Pass it back unchanged as
`cursor`, with the same filters, to get the next page; there is no offset parameter, and you should
not add your own `OBJECTID` filters. Where the sort is by object ID (most layers, and any
`query_layer` call without `order_by`) the cursor resumes after the last ID returned, so pages stay
correct even if the City adds or removes rows between calls. With any other sort it falls back to
an offset. A cursor reused with different filters is rejected rather than silently skipping rows.

> **Note:** The City of Cape Town publishes its Open Data across thirteen split feature services
> (`ODP_SPLIT_1` … `ODP_SPLIT_13`); a layer is addressed by both a `service` and a `layer_id`.
> The City serves them from two ArcGIS servers. The default is `esapqa.capetown.gov.za`, which the
> City's open data hub links to and which carries `ODP_SPLIT_9` and `ODP_SPLIT_13`; switch with
> `--server citymaps` (record counts differ between the two on some layers). When esapqa is
> unavailable (HTTP 5xx, connection failure or timeout), each split fails over to citymaps
> automatically, and for five minutes after that calls go straight to citymaps. citymaps does not
> publish `ODP_SPLIT_7` (load shedding), `ODP_SPLIT_9` or `ODP_SPLIT_13` as feature services, so
> those stay unavailable until esapqa is back. `service_info` says when a failover is active.
> `service_info` aggregates all of them into one catalogue (each entry tagged with its host
> service), and reports any split that is temporarily unavailable. Use it to discover the
> `service` + `layer_id` to pass to `layer_info`, `field_values`, and `query_layer`. Published IDs
> occasionally drift as the portal is republished, so prefer discovery over hard-coded IDs.
>
> Five further datasets live on ArcGIS Online rather than the split services, addressed as the
> services `SERVICE_REQUESTS`, `SERVICE_REQUESTS_SPATIAL`, `BUILDING_PLANS`, `POPULATION_ESTIMATES`
> and `TAXI_FARES` (layer `0`).
> The City republishes them under date-stamped service names, so the server resolves each from
> its stable hub item ID at startup and falls back to the last known URL; `service_info` and
> `layer_info` label them with the hub item's title, and `layer_info` reports the item's summary
> and last update as `source`. Four are tables, so they take `where`, `limit`, `cursor`,
> `omit_nulls` and `use_aliases` but no spatial filters; `SERVICE_REQUESTS_SPATIAL` is the geocoded
> subset of the service requests as points, so it takes `bbox` and `polygon` too (its date columns
> are `Created_On_Date` and `Completed_Date`, not the table's `CreatedOnDT`). Use `summarize_layer` for counts,
> totals and rankings rather than paging rows. In `service_requests`, `Ward` is a zero-padded
> string (`Ward = '062'`) and many rows carry a placeholder ward; dates filter as
> `DATE 'YYYY-MM-DD'`. Population estimates are keyed by suburb name: join them to
> `official_suburbs` (case-insensitively) to put them on a map.

## Install

### MCP Bundle (Claude Desktop, one-click)

Every [release](https://github.com/richardwooding/capetown-opendata-mcp/releases) attaches
**MCP Bundles** (`.mcpb`) — one per platform. Download the bundle matching your OS and
architecture (e.g. `capetown-opendata-mcp_<version>_darwin_arm64.mcpb`) and open it with
Claude Desktop to install. The bundle's settings screen lets you set an optional ArcGIS
token, request timeout, and cache TTL.

### Homebrew (macOS / Linux)

```sh
brew install richardwooding/tap/capetown-opendata-mcp
```

### Container image

```sh
docker run -i --rm ghcr.io/richardwooding/capetown-opendata-mcp:latest
```

### From source

```sh
go install github.com/richardwooding/capetown-opendata-mcp@latest
```

## Usage

By default the server speaks the MCP **stdio** transport:

```sh
capetown-opendata-mcp
```

### Claude Desktop / Claude Code config

```json
{
  "mcpServers": {
    "capetown-opendata": {
      "command": "capetown-opendata-mcp"
    }
  }
}
```

### HTTP transport

For remote or containerized deployments, run the streamable-HTTP transport:

```sh
capetown-opendata-mcp --transport http --http-addr :8080
```

### Configuration

All flags can also be set via environment variables (prefix `CAPETOWN_MCP_`):

| Flag | Env | Default | Description |
| --- | --- | --- | --- |
| `--transport` | `CAPETOWN_MCP_TRANSPORT` | `stdio` | `stdio` or `http`. |
| `--http-addr` | `CAPETOWN_MCP_HTTP_ADDR` | `:8080` | Listen address for the HTTP transport. |
| `--timeout` | `CAPETOWN_MCP_TIMEOUT` | `30s` | Per-request upstream timeout. |
| `--cache-ttl` | `CAPETOWN_MCP_CACHE_TTL` | `5m` | Response cache TTL (`0` disables caching). |
| `--arcgis-token` | `CAPETOWN_MCP_ARCGIS_TOKEN` | _(none)_ | Optional ArcGIS token for authenticated services. |
| `--max-response-tokens` | `CAPETOWN_MCP_MAX_RESPONSE_TOKENS` | `8000` | Approximate token budget for one tool response. Raise it for clients that accept larger tool results. |
| `--server` | `CAPETOWN_MCP_SERVER` | `esapqa` | City server for the `ODP_SPLIT_*` services: `esapqa`, `citymaps`, or an `https://…/rest/services/<folder>` URL. With `esapqa`, splits fail over to `citymaps` automatically when esapqa is down. |

## Development

```sh
go build ./...
go test -race ./...
golangci-lint run
goreleaser release --snapshot --clean   # local dry run
```

## Releasing

Pushing a `vX.Y.Z` tag triggers the release workflow, which uses
[GoReleaser](https://goreleaser.com) to:

- build binaries for linux/darwin/windows (amd64 + arm64),
- pack each binary into an **MCP Bundle** (`.mcpb`) and attach all six to the release,
- build and push a multi-arch OCI image to GHCR with [ko](https://ko.build),
- publish a Homebrew **cask** to [`richardwooding/homebrew-tap`](https://github.com/richardwooding/homebrew-tap).

The release requires a `HOMEBREW_TAP_GITHUB_TOKEN` repository secret (a PAT with `repo` scope on
the tap). GHCR uses the built-in `GITHUB_TOKEN`.

### MCP Bundles

`tools/mcpb` is a small, dependency-free (Go stdlib) packer that zips the server binary and a
generated `manifest.json` into a `.mcpb`. GoReleaser invokes it per build target, but you can
build a bundle for your current platform locally (no Node required):

```sh
go build -o capetown-opendata-mcp .
go run ./tools/mcpb pack -version dev
```

Because the manifest format selects a binary by OS only (not architecture), each release ships
one bundle per OS+arch.

## Sponsor

If this saves you time, you can [sponsor its maintenance](https://github.com/sponsors/richardwooding).
Sponsorship pays for the unglamorous half — triage, dependency bumps, release plumbing — and is
never a condition of getting help here.

## License

MIT — see [LICENSE](LICENSE).
