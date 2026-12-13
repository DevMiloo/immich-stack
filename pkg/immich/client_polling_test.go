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
