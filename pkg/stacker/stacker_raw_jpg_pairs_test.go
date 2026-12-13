package stacker

import (
	"testing"

	"github.com/majorfi/immich-stack/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtensionHelpers(t *testing.T) {
	developed := []string{"photo.jpg", "PHOTO.JPG", "img.jpeg", "img.JPEG", "shot.heic", "shot.HEIF", "fuji.HIF"}
	for _, f := range developed {
		assert.True(t, IsCameraDevelopedFile(f), "expected camera-developed: %s", f)
		assert.False(t, IsRAWFile(f), "expected not RAW: %s", f)
	}

	raws := []string{"DSCF0001.RAF", "dscf0001.raf", "DSC_0001.NEF", "IMG_0001.dng", "A7_0001.ARW", "EOS_001.CR3"}
	for _, f := range raws {
		assert.True(t, IsRAWFile(f), "expected RAW: %s", f)
		assert.False(t, IsCameraDevelopedFile(f), "expected not camera-developed: %s", f)
	}

	other := []string{"graphic.png", "clip.mp4", "clip.mov", "image.webp", "scan.tif", "noext", ".jpg"}
	for _, f := range other {
		if f != ".jpg" {
			assert.False(t, IsCameraDevelopedFile(f), "expected not camera-developed: %s", f)
		}
		assert.False(t, IsRAWFile(f), "expected not RAW: %s", f)
	}
}

func TestAssetDirAndBasename(t *testing.T) {
	assert.Equal(t, "/photos/2025/trip", AssetDir(utils.TAsset{OriginalPath: "/photos/2025/trip/DSC_0001.JPG"}))
	assert.Equal(t, "C:/Users/photos/trip", AssetDir(utils.TAsset{OriginalPath: `C:\Users\photos\trip\DSC_0001.JPG`}))
	assert.Equal(t, "", AssetDir(utils.TAsset{OriginalPath: "DSC_0001.JPG"}))
	assert.Equal(t, "", AssetDir(utils.TAsset{OriginalPath: ""}))

	assert.Equal(t, "dsc_0001", AssetBasename(utils.TAsset{OriginalFileName: "DSC_0001.JPG"}))
	assert.Equal(t, "photo.v2", AssetBasename(utils.TAsset{OriginalFileName: "Photo.V2.RAF"}))
	assert.Equal(t, "", AssetBasename(utils.TAsset{OriginalFileName: "noextension"}))
	assert.Equal(t, "", AssetBasename(utils.TAsset{OriginalFileName: ".jpg"}))
}

func TestFilterRawJpgPairs(t *testing.T) {
	makeAsset := func(id, fileName, path string) utils.TAsset {
		return utils.TAsset{
			ID:               id,
			OriginalFileName: fileName,
			OriginalPath:     path,
		}
	}

	stackIDs := func(stacks [][]utils.TAsset) [][]string {
		out := make([][]string, len(stacks))
		for i, s := range stacks {
			ids := make([]string, len(s))
			for j, a := range s {
				ids[j] = a.ID
			}
			out[i] = ids
		}
		return out
	}

	t.Run("pairs 1 JPG + 1 RAF in same directory", func(t *testing.T) {
		in := [][]utils.TAsset{{
			makeAsset("j1", "DSCF0001.JPG", "/photos/trip/DSCF0001.JPG"),
			makeAsset("r1", "DSCF0001.RAF", "/photos/trip/DSCF0001.RAF"),
		}}
		got := FilterRawJpgPairs(in)
		assert.Equal(t, [][]string{{"j1", "r1"}}, stackIDs(got))
	})

	t.Run("pairs HEIC/HEIF/HIF/JPEG with RAW", func(t *testing.T) {
		in := [][]utils.TAsset{
			{
				makeAsset("h1", "DSCF0002.HIF", "/photos/DSCF0002.HIF"),
				makeAsset("r1", "DSCF0002.RAF", "/photos/DSCF0002.RAF"),
			},
			{
				makeAsset("h2", "IMG_0003.HEIC", "/photos/IMG_0003.HEIC"),
				makeAsset("r2", "IMG_0003.DNG", "/photos/IMG_0003.DNG"),
			},
		}
		got := FilterRawJpgPairs(in)
		assert.Equal(t, [][]string{{"h1", "r1"}, {"h2", "r2"}}, stackIDs(got))
	})

	t.Run("never stacks JPG+JPG duplicates", func(t *testing.T) {
		in := [][]utils.TAsset{{
			makeAsset("j1", "DSC_0001.JPG", "/photos/DSC_0001.JPG"),
			makeAsset("j2", "DSC_0001.JPG", "/photos/DSC_0001.JPG"),
		}}
		got := FilterRawJpgPairs(in)
		assert.Empty(t, got)
	})

	t.Run("never stacks RAW+RAW (NEF+DNG)", func(t *testing.T) {
		in := [][]utils.TAsset{{
			makeAsset("n1", "DSC_0001.NEF", "/photos/DSC_0001.NEF"),
			makeAsset("d1", "DSC_0001.DNG", "/photos/DSC_0001.DNG"),
		}}
		got := FilterRawJpgPairs(in)
		assert.Empty(t, got)
	})

	t.Run("never stacks non-camera-developed extensions like PNG or MP4", func(t *testing.T) {
		in := [][]utils.TAsset{{
			makeAsset("p1", "DSC_0001.PNG", "/photos/DSC_0001.PNG"),
			makeAsset("v1", "DSC_0001.MP4", "/photos/DSC_0001.MP4"),
			makeAsset("r1", "DSC_0001.RAF", "/photos/DSC_0001.RAF"),
		}}
		got := FilterRawJpgPairs(in)
		assert.Empty(t, got)
	})

	t.Run("partitions by OriginalPath directory and never stacks across directories", func(t *testing.T) {
		in := [][]utils.TAsset{{
			makeAsset("jA", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG"),
			makeAsset("jB", "DSC_0001.JPG", "/photos/dirB/DSC_0001.JPG"),
			makeAsset("rB", "DSC_0001.RAF", "/photos/dirB/DSC_0001.RAF"),
			makeAsset("rA", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF"),
		}}
		got := FilterRawJpgPairs(in)
		assert.Equal(t, [][]string{{"jA", "rA"}, {"jB", "rB"}}, stackIDs(got))

		crossDir := [][]utils.TAsset{{
			makeAsset("jA", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG"),
			makeAsset("rB", "DSC_0001.RAF", "/photos/dirB/DSC_0001.RAF"),
		}}
		assert.Empty(t, FilterRawJpgPairs(crossDir))
	})

	t.Run("partitions by exact basename so ~2 edits do not stack with base pair", func(t *testing.T) {
		in := [][]utils.TAsset{{
			makeAsset("jEdit", "DSC_0001~2.JPG", "/photos/DSC_0001~2.JPG"),
			makeAsset("jBase", "DSC_0001.JPG", "/photos/DSC_0001.JPG"),
			makeAsset("rBase", "DSC_0001.RAF", "/photos/DSC_0001.RAF"),
		}}
		got := FilterRawJpgPairs(in)
		assert.Equal(t, [][]string{{"jBase", "rBase"}}, stackIDs(got))
	})

	t.Run("splits same-directory duplicates into separate 1-to-1 stacks", func(t *testing.T) {
		in := [][]utils.TAsset{{
			makeAsset("j1", "DSC_0001.JPG", "/photos/DSC_0001.JPG"),
			makeAsset("j2", "DSC_0001.JPG", "/photos/DSC_0001.JPG"),
			makeAsset("r1", "DSC_0001.RAF", "/photos/DSC_0001.RAF"),
			makeAsset("r2", "DSC_0001.RAF", "/photos/DSC_0001.RAF"),
		}}
		got := FilterRawJpgPairs(in)
		assert.Equal(t, [][]string{{"j1", "r1"}, {"j2", "r2"}}, stackIDs(got))
	})

	t.Run("1 JPG + 2 RAWs emits 1 pair respecting sortStack order and leaves extra RAW unstacked", func(t *testing.T) {
		in := [][]utils.TAsset{{
			makeAsset("j1", "DSC_0001.JPG", "/photos/DSC_0001.JPG"),
			makeAsset("d1", "DSC_0001.DNG", "/photos/DSC_0001.DNG"),
			makeAsset("n1", "DSC_0001.NEF", "/photos/DSC_0001.NEF"),
		}}
		got := FilterRawJpgPairs(in)
		assert.Equal(t, [][]string{{"j1", "d1"}}, stackIDs(got))
	})

	t.Run("preserves existing Immich Stack.ID pairing for stability across runs", func(t *testing.T) {
		j1 := makeAsset("j1", "DSC_0001.JPG", "/photos/DSC_0001.JPG")
		j2 := makeAsset("j2", "DSC_0001.JPG", "/photos/DSC_0001.JPG")
		r1 := makeAsset("r1", "DSC_0001.RAF", "/photos/DSC_0001.RAF")
		r2 := makeAsset("r2", "DSC_0001.RAF", "/photos/DSC_0001.RAF")
		j1.Stack = &utils.TStack{ID: "stack-A"}
		r2.Stack = &utils.TStack{ID: "stack-A"}
		j2.Stack = &utils.TStack{ID: "stack-B"}
		r1.Stack = &utils.TStack{ID: "stack-B"}

		got := FilterRawJpgPairs([][]utils.TAsset{{j1, j2, r1, r2}})
		assert.Equal(t, [][]string{{"j1", "r2"}, {"j2", "r1"}}, stackIDs(got))
	})

	t.Run("prefers active+active pair over unstacked trashed extra RAW", func(t *testing.T) {
		j1 := makeAsset("j1", "DSC_0001.JPG", "/photos/DSC_0001.JPG")
		dTrashed := makeAsset("d1", "DSC_0001.DNG", "/photos/DSC_0001.DNG")
		dTrashed.IsTrashed = true
		nActive := makeAsset("n1", "DSC_0001.NEF", "/photos/DSC_0001.NEF")

		// Even though d1 precedes n1 in sortStack order (e.g. .dng promoted before .nef),
		// active j1 pairs with active n1 so trashed d1 stays unpaired.
		got := FilterRawJpgPairs([][]utils.TAsset{{j1, dTrashed, nActive}})
		assert.Equal(t, [][]string{{"j1", "n1"}}, stackIDs(got))
	})

	t.Run("preserves sortStack parent/child order when RAW is promoted ahead of JPG", func(t *testing.T) {
		in := [][]utils.TAsset{{
			makeAsset("r1", "DSC_0001.RAF", "/photos/DSC_0001.RAF"),
			makeAsset("j1", "DSC_0001.JPG", "/photos/DSC_0001.JPG"),
		}}
		got := FilterRawJpgPairs(in)
		require.Len(t, got, 1)
		assert.Equal(t, []string{"r1", "j1"}, []string{got[0][0].ID, got[0][1].ID})
	})
}

func TestPartitionRawJpgBuckets(t *testing.T) {
	makeAsset := func(id, fileName, path string) utils.TAsset {
		return utils.TAsset{ID: id, OriginalFileName: fileName, OriginalPath: path}
	}

	in := [][]utils.TAsset{{
		makeAsset("jA", "DSC_0001.JPG", "/dirA/DSC_0001.JPG"),
		makeAsset("nA", "DSC_0001.NEF", "/dirA/DSC_0001.NEF"),
		makeAsset("dA", "DSC_0001.DNG", "/dirA/DSC_0001.DNG"),
		makeAsset("pA", "DSC_0001.PNG", "/dirA/DSC_0001.PNG"),
		makeAsset("rB", "DSC_0001.RAF", "/dirB/DSC_0001.RAF"),
	}}

	buckets := PartitionRawJpgBuckets(in)
	require.Len(t, buckets, 2)

	assert.Equal(t, []string{"jA", "nA", "dA"}, []string{buckets[0][0].ID, buckets[0][1].ID, buckets[0][2].ID})
	assert.Equal(t, []string{"rB"}, []string{buckets[1][0].ID})
}

func TestUsesLocalDateTimeCriteria(t *testing.T) {
	assert.True(t, UsesLocalDateTimeCriteria(""))
	assert.True(t, UsesLocalDateTimeCriteria(`[{"key":"originalFileName"},{"key":"localDateTime","delta":{"milliseconds":1000}}]`))
	assert.False(t, UsesLocalDateTimeCriteria(`[{"key":"originalFileName"}]`))
	assert.False(t, UsesLocalDateTimeCriteria(`[{"key":"localDateTime","delta":{"milliseconds":86400000}}]`))
	assert.True(t, UsesLocalDateTimeCriteria(`{"mode":"advanced","groups":[{"operator":"AND","criteria":[{"key":"originalFileName"},{"key":"localDateTime","delta":{"milliseconds":1000}}]}]}`))
	assert.False(t, UsesLocalDateTimeCriteria(`{"mode":"advanced","groups":[{"operator":"OR","criteria":[{"key":"originalFileName"},{"key":"localDateTime","delta":{"milliseconds":1000}}]}]}`))
}
