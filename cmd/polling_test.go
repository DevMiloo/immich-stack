package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/majorfi/immich-stack/pkg/utils"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiffNewAssets(t *testing.T) {
	initial := []utils.TAsset{{ID: "a1"}, {ID: "a2"}}
	seen := map[string]bool{"a1": true, "a2": true}

	t.Run("returns empty when no new IDs", func(t *testing.T) {
		newly, updated := diffNewAssets(initial, seen)
		assert.Empty(t, newly)
		assert.Equal(t, map[string]bool{"a1": true, "a2": true}, updated)
	})

	t.Run("detects newly added ID and prunes removed ID", func(t *testing.T) {
		// a2 was restored/removed from trash; a3 is newly trashed.
		current := []utils.TAsset{{ID: "a1"}, {ID: "a3"}}
		newly, updated := diffNewAssets(current, seen)
		require.Len(t, newly, 1)
		assert.Equal(t, "a3", newly[0].ID)
		assert.Equal(t, map[string]bool{"a1": true, "a3": true}, updated)

		// If a2 is trashed again later, it must be detected as new.
		retrashed := []utils.TAsset{{ID: "a1"}, {ID: "a2"}, {ID: "a3"}}
		newly2, _ := diffNewAssets(retrashed, updated)
		require.Len(t, newly2, 1)
		assert.Equal(t, "a2", newly2[0].ID)
	})
}

func TestDiffTrashChanges(t *testing.T) {
	seen := map[string]bool{"a1": true, "a2": true, "a3": true}
	current := []utils.TAsset{{ID: "a2"}, {ID: "a4"}}

	newly, disappeared, updated := diffTrashChanges(current, seen)
	require.Len(t, newly, 1)
	assert.Equal(t, "a4", newly[0].ID)
	assert.Equal(t, []string{"a1", "a3"}, disappeared)
	assert.Equal(t, map[string]bool{"a2": true, "a4": true}, updated)
}

func TestFilterStacksContainingAny(t *testing.T) {
	stacks := [][]utils.TAsset{
		{{ID: "a1"}, {ID: "a2"}},
		{{ID: "b1"}, {ID: "b2"}},
		{{ID: "c1"}, {ID: "c2"}},
	}
	got := filterStacksContainingAny(stacks, map[string]bool{"b2": true})
	require.Len(t, got, 1)
	assert.Equal(t, "b1", got[0][0].ID)
	assert.Equal(t, "b2", got[0][1].ID)
}

func TestFilterBasenameMatchingAssets(t *testing.T) {
	candidates := []utils.TAsset{
		{ID: "1", OriginalFileName: "DSC_0001.JPG"},
		{ID: "2", OriginalFileName: "dsc_0001.raf"},
		{ID: "3", OriginalFileName: "DSC_0002.JPG"},
		{ID: "4", OriginalFileName: "DSC_0001~2.JPG"},
	}
	triggers := []utils.TAsset{
		{ID: "t1", OriginalFileName: "DSC_0001.JPG"},
	}
	got := filterBasenameMatchingAssets(candidates, triggers)
	require.Len(t, got, 2)
	assert.Equal(t, "1", got[0].ID)
	assert.Equal(t, "2", got[1].ID)
}

func TestApplyEnrichedStacks(t *testing.T) {
	target := []utils.TAsset{
		{ID: "j1", OriginalFileName: "DSC_0001.JPG"},
		{ID: "r1", OriginalFileName: "DSC_0001.RAF"},
	}
	st := &utils.TStack{ID: "stack-1", PrimaryAssetID: "j1"}
	enriched := []utils.TAsset{
		{ID: "j1", Stack: st},
	}

	got := applyEnrichedStacks(target, enriched)
	require.NotNil(t, got[0].Stack)
	assert.Equal(t, "stack-1", got[0].Stack.ID)
	assert.Nil(t, got[1].Stack)
	// Ensure original slice was not mutated.
	assert.Nil(t, target[0].Stack)
}

func TestNextScheduleWake(t *testing.T) {
	t1 := time.Date(2026, 12, 13, 12, 0, 15, 0, time.UTC)
	t2 := time.Date(2026, 12, 13, 12, 1, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	assert.Equal(t, t1, nextScheduleWake(t3, time.Time{}, t2, t1))
	assert.Equal(t, t2, nextScheduleWake(t3, time.Time{}, t2))
	assert.True(t, nextScheduleWake(time.Time{}, time.Time{}).IsZero())
}

/**************************************************************************************************
** End-to-end stateful Immich mock server for fast trash polling (one-way cascade, fast-path skip,
** permanent delete 404, bidirectional co-restore, immediate re-stacking, and dry-run stability).
**************************************************************************************************/
type fakeImmichServer struct {
	mu                     sync.Mutex
	assets                 map[string]utils.TAsset
	missingAssetStatusCode int
	missingAssetBody       string
	trashedBatchIDs        [][]string
	restoredBatchIDs       [][]string
	createdStacks          [][]string
	deletedStacks          []string
	windowSearches         int
	assetGetCalls          int
}

func newFakeImmichServer(initial []utils.TAsset) (*fakeImmichServer, *httptest.Server) {
	f := &fakeImmichServer{
		assets:                 make(map[string]utils.TAsset, len(initial)),
		missingAssetStatusCode: http.StatusNotFound,
		missingAssetBody:       `{"message":"Not found"}`,
	}
	for _, a := range initial {
		f.assets[a.ID] = a
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/search/metadata":
			var req map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_, isTrashQuery := req["trashedAfter"]
			if !isTrashQuery {
				f.windowSearches++
			}
			items := make([]utils.TAsset, 0)
			for _, a := range f.assets {
				if isTrashQuery {
					if a.IsTrashed {
						items = append(items, a)
					}
				} else {
					if !a.IsTrashed {
						items = append(items, a)
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"assets": map[string]interface{}{
					"items":    items,
					"nextPage": "",
				},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/assets/"):
			f.assetGetCalls++
			id := strings.TrimPrefix(r.URL.Path, "/api/assets/")
			a, ok := f.assets[id]
			if !ok {
				w.WriteHeader(f.missingAssetStatusCode)
				_, _ = w.Write([]byte(f.missingAssetBody))
				return
			}
			_ = json.NewEncoder(w).Encode(a)

		case r.Method == http.MethodGet && r.URL.Path == "/api/stacks":
			primaryID := r.URL.Query().Get("primaryAssetId")
			out := make([]utils.TStack, 0)
			if primaryID != "" {
				if a, ok := f.assets[primaryID]; ok && a.Stack != nil && a.Stack.PrimaryAssetID == primaryID {
					out = append(out, *a.Stack)
				}
			}
			_ = json.NewEncoder(w).Encode(out)

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/stacks/"):
			stackID := strings.TrimPrefix(r.URL.Path, "/api/stacks/")
			f.deletedStacks = append(f.deletedStacks, stackID)
			_, _ = w.Write([]byte(`{}`))

		case r.Method == http.MethodDelete && r.URL.Path == "/api/assets":
			var req struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			f.trashedBatchIDs = append(f.trashedBatchIDs, req.IDs)
			for _, id := range req.IDs {
				if a, ok := f.assets[id]; ok {
					a.IsTrashed = true
					a.Stack = nil
					f.assets[id] = a
				}
			}
			_, _ = w.Write([]byte(`{}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/trash/restore/assets":
			var req struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			f.restoredBatchIDs = append(f.restoredBatchIDs, req.IDs)
			for _, id := range req.IDs {
				if a, ok := f.assets[id]; ok {
					a.IsTrashed = false
					f.assets[id] = a
				}
			}
			_, _ = w.Write([]byte(`{}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/stacks":
			var req struct {
				AssetIDs []string `json:"assetIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			f.createdStacks = append(f.createdStacks, req.AssetIDs)
			_, _ = w.Write([]byte(`{"id":"new-stack"}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	return f, srv
}

func setupPollingTestGlobals(t *testing.T, serverURL string, dry bool) {
	t.Helper()
	resetTestEnv()
	t.Cleanup(resetTestEnv)

	apiURL = serverURL + "/api"
	apiKey = "test-key"
	rawJpgPairs = true
	dryRun = dry
	stackConcurrency = 1
}

func TestPollTrashOnceOneWayCascadeAndFastPath(t *testing.T) {
	t0 := "2025-08-14T10:00:00.000000000Z"
	fake, srv := newFakeImmichServer([]utils.TAsset{
		{ID: "j1", OriginalFileName: "DSC_0001.JPG", OriginalPath: "/photos/dirA/DSC_0001.JPG", LocalDateTime: t0, OwnerID: "u1"},
		{ID: "r1", OriginalFileName: "DSC_0001.RAF", OriginalPath: "/photos/dirA/DSC_0001.RAF", LocalDateTime: t0, OwnerID: "u1"},
		{ID: "j2", OriginalFileName: "DSC_0002.JPG", OriginalPath: "/photos/dirA/DSC_0002.JPG", LocalDateTime: t0, OwnerID: "u1"},
		{ID: "r2", OriginalFileName: "DSC_0002.RAF", OriginalPath: "/photos/dirA/DSC_0002.RAF", LocalDateTime: t0, OwnerID: "u1"},
	})
	defer srv.Close()
	setupPollingTestGlobals(t, srv.URL, false)

	state := &userPollState{
		ownerID:     "u1",
		userLabel:   "Test User",
		seenTrashed: make(map[string]bool),
	}

	// 1. User trashes RAW r2 only: fast-path must skip window search and leave j2 active.
	fake.mu.Lock()
	r2 := fake.assets["r2"]
	r2.IsTrashed = true
	fake.assets["r2"] = r2
	fake.mu.Unlock()

	pollTrashOnceForUser("test-key", state, quietFixTrashLogger())

	assert.Equal(t, 0, fake.windowSearches, "RAW-only trash must skip window search")
	assert.Empty(t, fake.trashedBatchIDs, "RAW trash must never cascade to JPG")
	assert.False(t, fake.assets["j2"].IsTrashed)
	assert.True(t, state.seenTrashed["r2"])

	// 2. User trashes developed j1: one-way cascade must move paired r1 to trash.
	fake.mu.Lock()
	j1 := fake.assets["j1"]
	j1.IsTrashed = true
	fake.assets["j1"] = j1
	fake.mu.Unlock()

	pollTrashOnceForUser("test-key", state, quietFixTrashLogger())

	assert.Equal(t, 1, fake.windowSearches)
	require.Len(t, fake.trashedBatchIDs, 1)
	assert.Equal(t, []string{"r1"}, fake.trashedBatchIDs[0])
	assert.True(t, fake.assets["r1"].IsTrashed)
	assert.True(t, state.seenTrashed["j1"])
	assert.True(t, state.seenTrashed["r1"])
}

func TestPollTrashOnceBidirectionalRestoreAndPermanentDelete(t *testing.T) {
	t0 := "2025-08-14T10:00:00.000000000Z"

	t.Run("restoring JPG co-restores trashed RAF and immediately re-stacks [JPG, RAF]", func(t *testing.T) {
		fake, srv := newFakeImmichServer([]utils.TAsset{
			{ID: "j1", OriginalFileName: "DSC_0001.JPG", OriginalPath: "/photos/dirA/DSC_0001.JPG", LocalDateTime: t0, OwnerID: "u1", IsTrashed: false},
			{ID: "r1", OriginalFileName: "DSC_0001.RAF", OriginalPath: "/photos/dirA/DSC_0001.RAF", LocalDateTime: t0, OwnerID: "u1", IsTrashed: true},
		})
		defer srv.Close()
		setupPollingTestGlobals(t, srv.URL, false)

		// Both j1 and r1 were in trash on the previous tick; user just restored j1 in Immich UI.
		state := &userPollState{
			ownerID:     "u1",
			userLabel:   "Test User",
			seenTrashed: map[string]bool{"j1": true, "r1": true},
		}

		pollTrashOnceForUser("test-key", state, quietFixTrashLogger())

		require.Len(t, fake.restoredBatchIDs, 1)
		assert.Equal(t, []string{"r1"}, fake.restoredBatchIDs[0])
		assert.False(t, fake.assets["r1"].IsTrashed)
		require.Len(t, fake.createdStacks, 1)
		assert.Equal(t, []string{"j1", "r1"}, fake.createdStacks[0])
		assert.Empty(t, state.seenTrashed)
	})

	t.Run("restoring RAF co-restores trashed JPG and immediately re-stacks [JPG, RAF]", func(t *testing.T) {
		fake, srv := newFakeImmichServer([]utils.TAsset{
			{ID: "j1", OriginalFileName: "DSC_0001.JPG", OriginalPath: "/photos/dirA/DSC_0001.JPG", LocalDateTime: t0, OwnerID: "u1", IsTrashed: true},
			{ID: "r1", OriginalFileName: "DSC_0001.RAF", OriginalPath: "/photos/dirA/DSC_0001.RAF", LocalDateTime: t0, OwnerID: "u1", IsTrashed: false},
		})
		defer srv.Close()
		setupPollingTestGlobals(t, srv.URL, false)

		// Both j1 and r1 were in trash on the previous tick; user restored r1.
		state := &userPollState{
			ownerID:     "u1",
			userLabel:   "Test User",
			seenTrashed: map[string]bool{"j1": true, "r1": true},
		}

		pollTrashOnceForUser("test-key", state, quietFixTrashLogger())

		require.Len(t, fake.restoredBatchIDs, 1)
		assert.Equal(t, []string{"j1"}, fake.restoredBatchIDs[0])
		assert.False(t, fake.assets["j1"].IsTrashed)
		require.Len(t, fake.createdStacks, 1)
		assert.Equal(t, []string{"j1", "r1"}, fake.createdStacks[0])
		assert.Empty(t, state.seenTrashed)
	})

	t.Run("restoring RAF whose JPG was already active re-stacks immediately without restore call", func(t *testing.T) {
		fake, srv := newFakeImmichServer([]utils.TAsset{
			{ID: "j1", OriginalFileName: "DSC_0001.JPG", OriginalPath: "/photos/dirA/DSC_0001.JPG", LocalDateTime: t0, OwnerID: "u1", IsTrashed: false},
			{ID: "r1", OriginalFileName: "DSC_0001.RAF", OriginalPath: "/photos/dirA/DSC_0001.RAF", LocalDateTime: t0, OwnerID: "u1", IsTrashed: false},
		})
		defer srv.Close()
		setupPollingTestGlobals(t, srv.URL, false)

		// Only r1 was in trash previously; user restored r1 while j1 stayed active.
		state := &userPollState{
			ownerID:     "u1",
			userLabel:   "Test User",
			seenTrashed: map[string]bool{"r1": true},
		}

		pollTrashOnceForUser("test-key", state, quietFixTrashLogger())

		assert.Empty(t, fake.restoredBatchIDs)
		require.Len(t, fake.createdStacks, 1)
		assert.Equal(t, []string{"j1", "r1"}, fake.createdStacks[0])
		assert.Empty(t, state.seenTrashed)
	})

	t.Run("permanently deleted asset (404) is pruned from seenTrashed without co-restore or re-stack", func(t *testing.T) {
		fake, srv := newFakeImmichServer([]utils.TAsset{
			// j1 was permanently deleted (absent from server -> 404); r1 still in trash.
			{ID: "r1", OriginalFileName: "DSC_0001.RAF", OriginalPath: "/photos/dirA/DSC_0001.RAF", LocalDateTime: t0, OwnerID: "u1", IsTrashed: true},
		})
		defer srv.Close()
		setupPollingTestGlobals(t, srv.URL, false)

		state := &userPollState{
			ownerID:     "u1",
			userLabel:   "Test User",
			seenTrashed: map[string]bool{"j1": true, "r1": true},
		}

		pollTrashOnceForUser("test-key", state, quietFixTrashLogger())

		assert.Empty(t, fake.restoredBatchIDs)
		assert.Empty(t, fake.createdStacks)
		assert.Equal(t, map[string]bool{"r1": true}, state.seenTrashed)
	})

	t.Run("permanently deleted asset (400 Not found or no asset.read access) is pruned from seenTrashed without retry warnings", func(t *testing.T) {
		fake, srv := newFakeImmichServer([]utils.TAsset{
			// j1 was permanently deleted from Immich Trash (returns 400); r1 still in trash.
			{ID: "r1", OriginalFileName: "DSC_0001.RAF", OriginalPath: "/photos/dirA/DSC_0001.RAF", LocalDateTime: t0, OwnerID: "u1", IsTrashed: true},
		})
		fake.missingAssetStatusCode = http.StatusBadRequest
		fake.missingAssetBody = `{"message":"Not found or no asset.read access","error":"Bad Request","statusCode":400}`
		defer srv.Close()
		setupPollingTestGlobals(t, srv.URL, false)

		var logBuf bytes.Buffer
		logger := logrus.New()
		logger.SetOutput(&logBuf)
		logger.SetLevel(logrus.WarnLevel)

		state := &userPollState{
			ownerID:     "u1",
			userLabel:   "Test User",
			seenTrashed: map[string]bool{"j1": true, "r1": true},
		}

		pollTrashOnceForUser("test-key", state, logger)

		assert.Empty(t, fake.restoredBatchIDs)
		assert.Empty(t, fake.createdStacks)
		assert.Equal(t, map[string]bool{"r1": true}, state.seenTrashed)
		assert.Equal(t, 1, fake.assetGetCalls)
		assert.Empty(t, logBuf.String(), "permanent deletion must not emit retry warnings")

		// Next tick must not re-query the pruned asset.
		pollTrashOnceForUser("test-key", state, logger)
		assert.Equal(t, 1, fake.assetGetCalls)
		assert.Empty(t, logBuf.String())
	})

	t.Run("dry-run cascade does not trigger a false restore on the next tick", func(t *testing.T) {
		fake, srv := newFakeImmichServer([]utils.TAsset{
			{ID: "j1", OriginalFileName: "DSC_0001.JPG", OriginalPath: "/photos/dirA/DSC_0001.JPG", LocalDateTime: t0, OwnerID: "u1", IsTrashed: true},
			{ID: "r1", OriginalFileName: "DSC_0001.RAF", OriginalPath: "/photos/dirA/DSC_0001.RAF", LocalDateTime: t0, OwnerID: "u1", IsTrashed: false},
		})
		defer srv.Close()
		setupPollingTestGlobals(t, srv.URL, true)

		state := &userPollState{
			ownerID:     "u1",
			userLabel:   "Test User",
			seenTrashed: make(map[string]bool),
		}

		// Tick 1: dry-run previews trashing r1 (does not mutate server).
		pollTrashOnceForUser("test-key", state, quietFixTrashLogger())
		assert.Empty(t, fake.trashedBatchIDs)
		assert.Equal(t, map[string]bool{"j1": true}, state.seenTrashed)

		// Tick 2: r1 is still active on server; must NOT falsely think r1 was restored.
		pollTrashOnceForUser("test-key", state, quietFixTrashLogger())
		assert.Empty(t, fake.restoredBatchIDs)
		assert.Empty(t, fake.createdStacks)
		assert.Equal(t, map[string]bool{"j1": true}, state.seenTrashed)
	})

	t.Run("cleans up degenerate 1-asset remnant stack on child when re-stacking with REPLACE_STACKS=false", func(t *testing.T) {
		remnant := &utils.TStack{
			ID:             "remnant-s1",
			PrimaryAssetID: "r1",
			Assets:         []utils.TAsset{{ID: "r1"}},
		}
		fake, srv := newFakeImmichServer([]utils.TAsset{
			{ID: "j1", OriginalFileName: "DSC_0001.JPG", OriginalPath: "/photos/dirA/DSC_0001.JPG", LocalDateTime: t0, OwnerID: "u1", IsTrashed: false},
			{ID: "r1", OriginalFileName: "DSC_0001.RAF", OriginalPath: "/photos/dirA/DSC_0001.RAF", LocalDateTime: t0, OwnerID: "u1", IsTrashed: false, Stack: remnant},
		})
		defer srv.Close()
		setupPollingTestGlobals(t, srv.URL, false)
		replaceStacks = false

		state := &userPollState{
			ownerID:     "u1",
			userLabel:   "Test User",
			seenTrashed: map[string]bool{"j1": true},
		}

		pollTrashOnceForUser("test-key", state, quietFixTrashLogger())

		assert.Equal(t, []string{"remnant-s1"}, fake.deletedStacks)
		require.Len(t, fake.createdStacks, 1)
		assert.Equal(t, []string{"j1", "r1"}, fake.createdStacks[0])
	})
}
