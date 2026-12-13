/**************************************************************************************************
** Lightweight targeted-search and stack-enrichment helpers for frequent polling on large
** libraries (e.g. 100k+ assets). Avoids full-library pagination by querying only recently
** created assets, narrow capture-time windows, and per-asset stack metadata for small candidate
** slices.
**************************************************************************************************/

package immich

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/majorfi/immich-stack/pkg/utils"
)

/**************************************************************************************************
** TimeWindow represents an inclusive [After, Before] UTC capture-time range for targeted
** /search/metadata queries.
**************************************************************************************************/
type TimeWindow struct {
	After  time.Time
	Before time.Time
}

/**************************************************************************************************
** BuildCaptureWindows parses each asset's LocalDateTime, pads it by +/- padding (e.g. 25h to
** absorb all camera timezone offsets between localDateTime and UTC dateTimeOriginal), and
** merges overlapping/adjacent windows into a minimal sorted set.
**
** Returns hasUnparseable=true if any asset has an empty or unparseable LocalDateTime, signaling
** callers that a capture-time window query alone may miss companions for that asset.
**************************************************************************************************/
func BuildCaptureWindows(assets []utils.TAsset, padding time.Duration) ([]TimeWindow, bool) {
	if len(assets) == 0 {
		return nil, false
	}

	raw := make([]TimeWindow, 0, len(assets))
	hasUnparseable := false

	for _, asset := range assets {
		if asset.LocalDateTime == "" {
			hasUnparseable = true
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, asset.LocalDateTime)
		if err != nil {
			t, err = time.Parse(time.RFC3339, asset.LocalDateTime)
			if err != nil {
				hasUnparseable = true
				continue
			}
		}
		tUTC := t.UTC()
		raw = append(raw, TimeWindow{
			After:  tUTC.Add(-padding),
			Before: tUTC.Add(padding),
		})
	}

	if len(raw) == 0 {
		return nil, hasUnparseable
	}

	sort.Slice(raw, func(i, j int) bool {
		return raw[i].After.Before(raw[j].After)
	})

	merged := []TimeWindow{raw[0]}
	for _, w := range raw[1:] {
		last := &merged[len(merged)-1]
		if !w.After.After(last.Before) {
			if w.Before.After(last.Before) {
				last.Before = w.Before
			}
		} else {
			merged = append(merged, w)
		}
	}

	return merged, hasUnparseable
}

/**************************************************************************************************
** FetchRecentAssets queries POST /search/metadata for assets created after createdAfter.
** When idle (no new uploads), this completes in a single lightweight HTTP request regardless
** of total library size.
**************************************************************************************************/
func (c *Client) FetchRecentAssets(size int, createdAfter time.Time) ([]utils.TAsset, error) {
	seen := make(map[string]bool)
	var assets []utils.TAsset
	createdAfterStr := createdAfter.UTC().Format(time.RFC3339)

	for _, assetType := range c.assetTypesForSearch() {
		page := 1
		for {
			var response utils.TSearchResponse
			payload := map[string]interface{}{
				"size":         size,
				"page":         page,
				"order":        "asc",
				"type":         assetType,
				"isVisible":    true,
				"withStacked":  true,
				"withArchived": c.withArchived,
				"withDeleted":  false,
				"withExif":     true,
				"createdAfter": createdAfterStr,
			}
			if err := c.doRequest(http.MethodPost, "/search/metadata", payload, &response); err != nil {
				return nil, fmt.Errorf("error fetching recent assets: %w", err)
			}
			for _, asset := range response.Assets.Items {
				if asset.IsTrashed || seen[asset.ID] {
					continue
				}
				seen[asset.ID] = true
				assets = append(assets, asset)
			}
			if response.Assets.NextPage == "" || response.Assets.NextPage == "0" {
				break
			}
			nextPageInt, err := strconv.Atoi(response.Assets.NextPage)
			if err != nil || nextPageInt == 0 {
				break
			}
			page = nextPageInt
		}
	}

	return assets, nil
}

/**************************************************************************************************
** FetchAssetsInWindows fetches non-trashed assets across one or more capture-time windows using
** takenAfter/takenBefore filters on POST /search/metadata, deduplicating across windows and
** asset types.
**************************************************************************************************/
func (c *Client) FetchAssetsInWindows(size int, windows []TimeWindow) ([]utils.TAsset, error) {
	if len(windows) == 0 {
		return nil, nil
	}

	seen := make(map[string]bool)
	var allAssets []utils.TAsset

	for _, w := range windows {
		takenAfterStr := w.After.UTC().Format(time.RFC3339)
		takenBeforeStr := w.Before.UTC().Format(time.RFC3339)

		for _, assetType := range c.assetTypesForSearch() {
			page := 1
			for {
				var response utils.TSearchResponse
				payload := map[string]interface{}{
					"size":         size,
					"page":         page,
					"order":        "asc",
					"type":         assetType,
					"isVisible":    true,
					"withStacked":  true,
					"withArchived": c.withArchived,
					"withDeleted":  c.withDeleted,
					"withExif":     true,
					"takenAfter":   takenAfterStr,
					"takenBefore":  takenBeforeStr,
				}
				if err := c.doRequest(http.MethodPost, "/search/metadata", payload, &response); err != nil {
					return nil, fmt.Errorf("error fetching assets in window [%s, %s]: %w", takenAfterStr, takenBeforeStr, err)
				}
				for _, asset := range response.Assets.Items {
					if seen[asset.ID] {
						continue
					}
					seen[asset.ID] = true
					allAssets = append(allAssets, asset)
				}
				if response.Assets.NextPage == "" || response.Assets.NextPage == "0" {
					break
				}
				nextPageInt, err := strconv.Atoi(response.Assets.NextPage)
				if err != nil || nextPageInt == 0 {
					break
				}
				page = nextPageInt
			}
		}
	}

	return allAssets, nil
}

/**************************************************************************************************
** isAssetNotFound reports whether an error from GET /assets/{id} indicates the asset no longer
** exists. Immich returns 404 Not Found on some versions and 400 Bad Request with
** {"message":"Not found or no asset.read access"} when an asset has been permanently deleted from
** Trash (Immich's access guard uses 400 for missing assets, while missing API key permissions
** return 403 Forbidden). Other 400 responses (e.g. malformed UUIDs) remain errors.
**************************************************************************************************/
func isAssetNotFound(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode == http.StatusNotFound {
		return true
	}
	if apiErr.StatusCode == http.StatusBadRequest {
		var payload struct {
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(apiErr.Body), &payload) == nil {
			return strings.Contains(strings.ToLower(payload.Message), "not found or no asset.read access")
		}
		return strings.Contains(strings.ToLower(apiErr.Body), "not found or no asset.read access")
	}
	return false
}

/**************************************************************************************************
** GetAssetOrNil fetches a single asset via GET /assets/{id} with transient upstream retries.
** Returns (nil, nil) when Immich reports the asset as missing (404 Not Found, or 400 Bad Request
** with "Not found or no asset.read access", which Immich returns when an asset is permanently
** deleted from Trash), allowing callers to distinguish permanent deletion from a restore.
**************************************************************************************************/
func (c *Client) GetAssetOrNil(assetID string) (*utils.TAsset, error) {
	asset, err := c.getAssetWithRetry(assetID, 4)
	if err != nil {
		if isAssetNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &asset, nil
}

/**************************************************************************************************
** EnrichAssetsWithStacks populates asset.Stack for a small slice of candidate assets using
** targeted GET /assets/{id} lookups (Phase 1) plus GET /stacks?primaryAssetId=X (Phase 2) for
** discovered primaries and unstacked candidates, ensuring stack.Assets contains the complete
** authoritative member list (and recovering archived primaries) without calling GET /stacks.
**************************************************************************************************/
func (c *Client) EnrichAssetsWithStacks(assets []utils.TAsset) []utils.TAsset {
	if len(assets) == 0 {
		return assets
	}

	ids := make([]string, len(assets))
	for i, a := range assets {
		ids[i] = a.ID
	}

	concurrency := max(c.stackConcurrency, 10)
	stacksByID, noStackIDs, failed := c.phase1Lookups(ids, concurrency)
	if failed > 0 {
		c.logger.Debugf("EnrichAssetsWithStacks: %d/%d per-asset lookups failed", failed, len(ids))
	}

	// Query /stacks?primaryAssetId=X for both discovered primary IDs (to obtain complete
	// stack.Assets even if a sibling was outside the candidate slice) and noStackIDs (to recover
	// archived primaries whose /assets/{id} response strips stack info).
	seenLookup := make(map[string]bool, len(noStackIDs)+len(stacksByID))
	lookupIDs := make([]string, 0, len(noStackIDs)+len(stacksByID))
	for _, id := range noStackIDs {
		if id != "" && !seenLookup[id] {
			seenLookup[id] = true
			lookupIDs = append(lookupIDs, id)
		}
	}
	for _, st := range stacksByID {
		if st.PrimaryAssetID != "" && !seenLookup[st.PrimaryAssetID] {
			seenLookup[st.PrimaryAssetID] = true
			lookupIDs = append(lookupIDs, st.PrimaryAssetID)
		}
	}
	if len(lookupIDs) > 0 {
		_, p2Failed := c.phase2Fallback(lookupIDs, concurrency, stacksByID)
		if p2Failed > 0 {
			c.logger.Debugf("EnrichAssetsWithStacks: %d/%d primary stack lookups failed", p2Failed, len(lookupIDs))
		}
	}

	stacksByAssetID := make(map[string]utils.TStack)
	for _, st := range stacksByID {
		for _, member := range st.Assets {
			stacksByAssetID[member.ID] = *st
		}
	}

	enriched := make([]utils.TAsset, len(assets))
	copy(enriched, assets)
	for i := range enriched {
		if st, ok := stacksByAssetID[enriched[i].ID]; ok {
			stCopy := st
			enriched[i].Stack = &stCopy
		}
	}
	return enriched
}
