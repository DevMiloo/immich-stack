package main

import (
	"testing"
	"time"

	"github.com/majorfi/immich-stack/pkg/utils"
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
