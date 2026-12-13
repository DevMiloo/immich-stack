package immich

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/majorfi/immich-stack/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildCaptureWindows(t *testing.T) {
	pad := 25 * time.Hour

	t.Run("merges overlapping windows into one", func(t *testing.T) {
		assets := []utils.TAsset{
			{ID: "a1", LocalDateTime: "2025-08-14T10:00:00Z"},
			{ID: "a2", LocalDateTime: "2025-08-14T15:00:00Z"},
			{ID: "a3", LocalDateTime: "2025-08-15T00:00:00Z"},
		}
		windows, unparseable := BuildCaptureWindows(assets, pad)
		assert.False(t, unparseable)
		require.Len(t, windows, 1)
		assert.Equal(t, time.Date(2025, 8, 13, 9, 0, 0, 0, time.UTC), windows[0].After)
		assert.Equal(t, time.Date(2025, 8, 16, 1, 0, 0, 0, time.UTC), windows[0].Before)
	})

	t.Run("keeps distant dates as separate sorted windows", func(t *testing.T) {
		assets := []utils.TAsset{
			{ID: "a2", LocalDateTime: "2025-12-01T12:00:00Z"},
			{ID: "a1", LocalDateTime: "2025-01-10T12:00:00Z"},
		}
		windows, unparseable := BuildCaptureWindows(assets, pad)
		assert.False(t, unparseable)
		require.Len(t, windows, 2)
		assert.True(t, windows[0].After.Before(windows[1].After))
	})

	t.Run("reports unparseable or empty LocalDateTime", func(t *testing.T) {
		assets := []utils.TAsset{
			{ID: "a1", LocalDateTime: ""},
			{ID: "a2", LocalDateTime: "2025-08-14T10:00:00Z"},
		}
		windows, unparseable := BuildCaptureWindows(assets, pad)
		assert.True(t, unparseable)
		require.Len(t, windows, 1)
	})
}

type pollingCaptureTransport struct {
	bodies    []map[string]interface{}
	responses []string
	callIdx   int
}

func (p *pollingCaptureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		var m map[string]interface{}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &m); err != nil {
				return nil, err
			}
			p.bodies = append(p.bodies, m)
		}
	}
	respBody := `{"assets":{"items":[],"nextPage":""}}`
	if p.callIdx < len(p.responses) {
		respBody = p.responses[p.callIdx]
	}
	p.callIdx++
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(respBody)),
	}, nil
}

func TestFetchTrashedAssetsUsesTrashedAfterFilter(t *testing.T) {
	transport := &pollingCaptureTransport{}
	client := &Client{
		apiKey: "test",
		apiURL: "http://test/api",
		logger: newSilentLogger(),
		client: &http.Client{Transport: transport},
	}

	_, err := client.FetchTrashedAssets(1000)
	require.NoError(t, err)
	require.Len(t, transport.bodies, 1)
	assert.Equal(t, true, transport.bodies[0]["withDeleted"])
	assert.Equal(t, "1970-01-01T00:00:00.000Z", transport.bodies[0]["trashedAfter"])
}

func TestFetchRecentAssetsSendsCreatedAfterAndSkipsTrashed(t *testing.T) {
	transport := &pollingCaptureTransport{
		responses: []string{
			`{"assets":{"items":[{"id":"a1","originalFileName":"DSC_0001.JPG","isTrashed":false},{"id":"t1","originalFileName":"DEL.JPG","isTrashed":true}],"nextPage":""}}`,
		},
	}
	client := &Client{
		apiKey: "test",
		apiURL: "http://test/api",
		logger: newSilentLogger(),
		client: &http.Client{Transport: transport},
	}

	since := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	assets, err := client.FetchRecentAssets(1000, since)
	require.NoError(t, err)
	require.Len(t, transport.bodies, 1)
	assert.Equal(t, "2026-12-13T12:00:00Z", transport.bodies[0]["createdAfter"])
	require.Len(t, assets, 1)
	assert.Equal(t, "a1", assets[0].ID)
}

func TestFetchAssetsInWindowsDeduplicates(t *testing.T) {
	transport := &pollingCaptureTransport{
		responses: []string{
			`{"assets":{"items":[{"id":"a1","originalFileName":"DSC_0001.JPG"}],"nextPage":""}}`,
			`{"assets":{"items":[{"id":"a1","originalFileName":"DSC_0001.JPG"},{"id":"a2","originalFileName":"DSC_0001.RAF"}],"nextPage":""}}`,
		},
	}
	client := &Client{
		apiKey: "test",
		apiURL: "http://test/api",
		logger: newSilentLogger(),
		client: &http.Client{Transport: transport},
	}

	windows := []TimeWindow{
		{After: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), Before: time.Date(2025, 1, 3, 0, 0, 0, 0, time.UTC)},
		{After: time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC), Before: time.Date(2025, 2, 3, 0, 0, 0, 0, time.UTC)},
	}
	assets, err := client.FetchAssetsInWindows(1000, windows)
	require.NoError(t, err)
	require.Len(t, transport.bodies, 2)
	assert.Equal(t, "2025-01-01T00:00:00Z", transport.bodies[0]["takenAfter"])
	assert.Equal(t, "2025-01-03T00:00:00Z", transport.bodies[0]["takenBefore"])
	require.Len(t, assets, 2)
	assert.Equal(t, "a1", assets[0].ID)
	assert.Equal(t, "a2", assets[1].ID)
}

func TestGetAssetOrNil(t *testing.T) {
	handler := func(req *http.Request) (int, string) {
		switch req.URL.Path {
		case "/api/assets/restored-1":
			return http.StatusOK, `{"id":"restored-1","originalFileName":"DSC_0001.JPG","isTrashed":false}`
		case "/api/assets/deleted-404":
			return http.StatusNotFound, `{"message":"Asset not found"}`
		case "/api/assets/deleted-400":
			return http.StatusBadRequest, `{"message":"Not found or no asset.read access","error":"Bad Request","statusCode":400}`
		case "/api/assets/deleted-400-minimal":
			return http.StatusBadRequest, `{"message":"Not found or no asset.read access"}`
		case "/api/assets/bad-request-400":
			return http.StatusBadRequest, `{"message":"Invalid UUID","error":"Bad Request","statusCode":400}`
		case "/api/assets/bad-request-array-400":
			return http.StatusBadRequest, `{"message":["id must be a UUID"],"error":"Bad Request","statusCode":400}`
		case "/api/assets/forbidden-403":
			return http.StatusForbidden, `{"message":"Missing required permission","error":"Forbidden","statusCode":403}`
		case "/api/assets/error-500":
			return http.StatusInternalServerError, `{"message":"boom"}`
		default:
			return http.StatusNotFound, `{}`
		}
	}

	client := &Client{
		apiKey: "test",
		apiURL: "http://test/api",
		logger: newSilentLogger(),
		client: &http.Client{Transport: &pathRouterMockTransport{handler: handler}},
	}

	t.Run("returns asset when found", func(t *testing.T) {
		asset, err := client.GetAssetOrNil("restored-1")
		require.NoError(t, err)
		require.NotNil(t, asset)
		assert.Equal(t, "restored-1", asset.ID)
		assert.False(t, asset.IsTrashed)
	})

	t.Run("returns nil,nil on 404 permanent delete", func(t *testing.T) {
		asset, err := client.GetAssetOrNil("deleted-404")
		require.NoError(t, err)
		assert.Nil(t, asset)
	})

	t.Run("returns nil,nil on 400 Not found or no asset.read access", func(t *testing.T) {
		asset, err := client.GetAssetOrNil("deleted-400")
		require.NoError(t, err)
		assert.Nil(t, asset)

		asset, err = client.GetAssetOrNil("deleted-400-minimal")
		require.NoError(t, err)
		assert.Nil(t, asset)
	})

	t.Run("propagates unrelated 400 errors", func(t *testing.T) {
		asset, err := client.GetAssetOrNil("bad-request-400")
		require.Error(t, err)
		assert.Nil(t, asset)

		asset, err = client.GetAssetOrNil("bad-request-array-400")
		require.Error(t, err)
		assert.Nil(t, asset)
	})

	t.Run("propagates 403 permission errors", func(t *testing.T) {
		asset, err := client.GetAssetOrNil("forbidden-403")
		require.Error(t, err)
		assert.Nil(t, asset)
	})

	t.Run("propagates non-404 server errors", func(t *testing.T) {
		asset, err := client.GetAssetOrNil("error-500")
		require.Error(t, err)
		assert.Nil(t, asset)
	})
}

func TestEnrichAssetsWithStacksAuthoritativeMembers(t *testing.T) {
	handler := func(req *http.Request) (int, string) {
		switch {
		case req.URL.Path == "/api/assets/a1":
			return http.StatusOK, `{"id":"a1","stack":{"id":"s1","primaryAssetId":"a1"}}`
		case req.URL.Path == "/api/stacks" && req.URL.RawQuery == "primaryAssetId=a1":
			return http.StatusOK, `[{"id":"s1","primaryAssetId":"a1","assets":[{"id":"a1"},{"id":"a2"}]}]`
		default:
			return http.StatusOK, `[]`
		}
	}

	client := &Client{
		apiKey: "test",
		apiURL: "http://test/api",
		logger: newSilentLogger(),
		client: &http.Client{Transport: &pathRouterMockTransport{handler: handler}},
	}

	// Only a1 is passed in, yet phase-2 /stacks?primaryAssetId=a1 populates full Assets=[a1, a2].
	enriched := client.EnrichAssetsWithStacks([]utils.TAsset{{ID: "a1"}})
	require.Len(t, enriched, 1)
	require.NotNil(t, enriched[0].Stack)
	assert.Equal(t, "s1", enriched[0].Stack.ID)
	require.Len(t, enriched[0].Stack.Assets, 2)
}
