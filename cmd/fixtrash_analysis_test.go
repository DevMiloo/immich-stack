package main

import (
	"io"
	"testing"

	"github.com/majorfi/immich-stack/pkg/utils"
	"github.com/sirupsen/logrus"
)

func quietFixTrashLogger() *logrus.Logger {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	return logger
}

func TestHasActiveCopy(t *testing.T) {
	t0 := "2024-01-01T10:00:00.000000000Z"
	otherDay := "2025-05-05T10:00:00.000000000Z"
	trashed := utils.TAsset{
		ID:               "trashed",
		OriginalFileName: "IMG_1234.jpg",
		LocalDateTime:    t0,
		IsTrashed:        true,
	}
	activeAsset := func(fileName, localDateTime string) utils.TAsset {
		return utils.TAsset{ID: "active", OriginalFileName: fileName, LocalDateTime: localDateTime}
	}

	tests := []struct {
		name   string
		active utils.TAsset
		want   bool
	}{
		{name: "same name and capture time is a copy", active: activeAsset("IMG_1234.jpg", t0), want: true},
		{name: "sub-second capture drift is still a copy", active: activeAsset("IMG_1234.jpg", "2024-01-01T10:00:00.123000000Z"), want: true},
		{name: "two seconds apart is not a copy", active: activeAsset("IMG_1234.jpg", "2024-01-01T10:00:02.000000000Z"), want: false},
		{name: "recycled name from another photo is not a copy", active: activeAsset("IMG_1234.jpg", otherDay), want: false},
		{name: "different filename is not a copy", active: activeAsset("IMG_9999.jpg", t0), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			byFilename := map[string][]utils.TAsset{
				tt.active.OriginalFileName: {tt.active},
			}
			if got := hasActiveCopy(trashed, byFilename, false); got != tt.want {
				t.Fatalf("hasActiveCopy() = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("no active asset with that filename", func(t *testing.T) {
		if hasActiveCopy(trashed, map[string][]utils.TAsset{}, false) {
			t.Fatal("hasActiveCopy() = true with empty active map, want false")
		}
	})

	t.Run("sameDirOnly distinguishes copies in different OriginalPath directories", func(t *testing.T) {
		trashedInA := utils.TAsset{
			ID:               "tA",
			OriginalFileName: "DSC_0001.JPG",
			OriginalPath:     "/photos/dirA/DSC_0001.JPG",
			LocalDateTime:    t0,
			IsTrashed:        true,
		}
		activeInB := utils.TAsset{
			ID:               "aB",
			OriginalFileName: "DSC_0001.JPG",
			OriginalPath:     "/photos/dirB/DSC_0001.JPG",
			LocalDateTime:    t0,
		}
		activeInA := utils.TAsset{
			ID:               "aA",
			OriginalFileName: "DSC_0001.JPG",
			OriginalPath:     "/photos/dirA/DSC_0001.JPG",
			LocalDateTime:    t0,
		}
		byNameOtherDir := map[string][]utils.TAsset{"DSC_0001.JPG": {activeInB}}
		if hasActiveCopy(trashedInA, byNameOtherDir, true) {
			t.Fatal("hasActiveCopy(sameDirOnly=true) = true for active copy in another directory, want false")
		}
		if !hasActiveCopy(trashedInA, byNameOtherDir, false) {
			t.Fatal("hasActiveCopy(sameDirOnly=false) = false for active copy in another directory, want true")
		}
		byNameSameDir := map[string][]utils.TAsset{"DSC_0001.JPG": {activeInB, activeInA}}
		if !hasActiveCopy(trashedInA, byNameSameDir, true) {
			t.Fatal("hasActiveCopy(sameDirOnly=true) = false when active copy exists in same directory, want true")
		}
	})
}

func TestFindStackRelatedAssets(t *testing.T) {
	// Helper matching the default criteria: base name before "~"/"." plus 1s time buckets.
	asset := func(id, fileName, localDateTime string, trashed bool) utils.TAsset {
		return utils.TAsset{
			ID:               id,
			OriginalFileName: fileName,
			LocalDateTime:    localDateTime,
			FileCreatedAt:    "2024-01-01T10:00:00Z",
			FileModifiedAt:   "2024-01-01T10:00:00Z",
			UpdatedAt:        "2024-01-01T10:00:00Z",
			IsTrashed:        trashed,
		}
	}
	t0 := "2024-01-01T10:00:00.000000000Z"

	tests := []struct {
		name          string
		trashed       []utils.TAsset
		active        []utils.TAsset
		wantToTrash   []string
		wantReplaced  int
		wantTriggerOf map[string]string
	}{
		{
			name:          "trashed JPG pulls its DNG companion",
			trashed:       []utils.TAsset{asset("t1", "IMG_1234.jpg", t0, true)},
			active:        []utils.TAsset{asset("a1", "IMG_1234.dng", t0, false)},
			wantToTrash:   []string{"a1"},
			wantTriggerOf: map[string]string{"a1": "IMG_1234.jpg"},
		},
		{
			// The HIGH regression from the holistic review: trashing one duplicate must
			// not cascade the surviving copy or its RAW companion.
			name: "trashed duplicate keeps the surviving copy and its companions",
			trashed: []utils.TAsset{
				asset("t1", "IMG_1234.jpg", t0, true),
			},
			active: []utils.TAsset{
				asset("a1", "IMG_1234.jpg", t0, false),
				asset("a2", "IMG_1234.dng", t0, false),
			},
			wantToTrash:  []string{},
			wantReplaced: 1,
		},
		{
			// A recycled filename from an unrelated photo must not suppress the cascade.
			name: "recycled filename does not suppress the cascade",
			trashed: []utils.TAsset{
				asset("t1", "DSC_0001.jpg", t0, true),
			},
			active: []utils.TAsset{
				asset("a1", "DSC_0001.dng", t0, false),
				asset("b1", "DSC_0001.jpg", "2025-05-05T10:00:00.000000000Z", false),
			},
			wantToTrash:   []string{"a1"},
			wantTriggerOf: map[string]string{"a1": "DSC_0001.jpg"},
		},
		{
			// Sub-second capture drift between two uploads of the same photo: the copy
			// detection must still fire, otherwise the survivor gets cascaded.
			name: "trashed duplicate with sub-second drift keeps the survivor",
			trashed: []utils.TAsset{
				asset("t1", "IMG_1234.jpg", "2024-01-01T10:00:00.123000000Z", true),
			},
			active: []utils.TAsset{
				asset("a1", "IMG_1234.jpg", t0, false),
				asset("a2", "IMG_1234.dng", t0, false),
			},
			wantToTrash:  []string{},
			wantReplaced: 1,
		},
		{
			name: "archived group members are never cascaded",
			trashed: []utils.TAsset{
				asset("t1", "IMG_1234.jpg", t0, true),
			},
			active: []utils.TAsset{
				asset("a1", "IMG_1234.dng", t0, false),
				func() utils.TAsset {
					a := asset("a2", "IMG_1234.heic", t0, false)
					a.IsArchived = true
					return a
				}(),
			},
			wantToTrash: []string{"a1"},
		},
		{
			name:        "trashed asset without companions",
			trashed:     []utils.TAsset{asset("t1", "IMG_1234.jpg", t0, true)},
			active:      []utils.TAsset{asset("a1", "IMG_9999.jpg", t0, false)},
			wantToTrash: []string{},
		},
		{
			name: "two trashed variants mark the shared companion once",
			trashed: []utils.TAsset{
				asset("t1", "PIC~1.jpg", t0, true),
				asset("t2", "PIC~2.jpg", t0, true),
			},
			active:      []utils.TAsset{asset("a1", "PIC.dng", t0, false)},
			wantToTrash: []string{"a1"},
		},
		{
			name:    "active-only groups stay untouched",
			trashed: []utils.TAsset{asset("t1", "IMG_1234.jpg", t0, true)},
			active: []utils.TAsset{
				asset("a1", "IMG_1234.dng", t0, false),
				asset("b1", "OTHER.jpg", t0, false),
				asset("b2", "OTHER.dng", t0, false),
			},
			wantToTrash: []string{"a1"},
		},
		{
			// Combined-run semantics: t2 bridges the 800ms gaps, so a1 at +1.6s joins
			// the group even though it is more than 1s away from t1.
			name: "trashed assets bridge time buckets",
			trashed: []utils.TAsset{
				asset("t1", "PIC~1.jpg", "2024-01-01T10:00:00.000000000Z", true),
				asset("t2", "PIC~2.jpg", "2024-01-01T10:00:00.800000000Z", true),
			},
			active:      []utils.TAsset{asset("a1", "PIC~3.jpg", "2024-01-01T10:00:01.600000000Z", false)},
			wantToTrash: []string{"a1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toTrash, triggeredBy, replaced, err := findStackRelatedAssets(
				tt.trashed, tt.active, "", "", "", false, quietFixTrashLogger())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if replaced != tt.wantReplaced {
				t.Fatalf("replacedCount = %d, want %d", replaced, tt.wantReplaced)
			}
			if len(toTrash) != len(tt.wantToTrash) {
				t.Fatalf("marked %d assets (%v), want %d (%v)", len(toTrash), toTrash, len(tt.wantToTrash), tt.wantToTrash)
			}
			for _, id := range tt.wantToTrash {
				if _, ok := toTrash[id]; !ok {
					t.Fatalf("asset %s not marked for trash; got %v", id, toTrash)
				}
				if triggeredBy[id] == "" {
					t.Fatalf("asset %s has no trigger recorded", id)
				}
			}
			for id, wantTrigger := range tt.wantTriggerOf {
				if triggeredBy[id] != wantTrigger {
					t.Fatalf("triggeredBy[%s] = %q, want %q", id, triggeredBy[id], wantTrigger)
				}
			}
		})
	}
}

func TestFindStackRelatedAssetsInvalidCriteria(t *testing.T) {
	trashed := []utils.TAsset{{ID: "t1", OriginalFileName: "a.jpg", IsTrashed: true}}
	active := []utils.TAsset{{ID: "a1", OriginalFileName: "a.dng"}}

	_, _, _, err := findStackRelatedAssets(trashed, active, `{"mode":"advanced"}`, "", "", false, quietFixTrashLogger())
	if err == nil {
		t.Fatal("expected an error for advanced criteria without groups or expression")
	}
}

func TestFindStackRelatedAssetsNeverMarksTrashedOrTriggers(t *testing.T) {
	t0 := "2024-01-01T10:00:00.000000000Z"
	trashed := []utils.TAsset{
		{ID: "t1", OriginalFileName: "PIC~1.jpg", LocalDateTime: t0, IsTrashed: true},
		{ID: "t2", OriginalFileName: "PIC~2.jpg", LocalDateTime: t0, IsTrashed: true},
	}
	active := []utils.TAsset{
		{ID: "a1", OriginalFileName: "PIC.dng", LocalDateTime: t0},
	}

	toTrash, _, _, err := findStackRelatedAssets(trashed, active, "", "", "", false, quietFixTrashLogger())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, id := range []string{"t1", "t2"} {
		if _, ok := toTrash[id]; ok {
			t.Fatalf("trashed trigger %s must never be re-marked for trash", id)
		}
	}
}

func TestFindStackRelatedAssetsRawJpgPairs(t *testing.T) {
	t0 := "2024-01-01T10:00:00.000000000Z"
	asset := func(id, fileName, path string, trashed bool) utils.TAsset {
		return utils.TAsset{
			ID:               id,
			OriginalFileName: fileName,
			OriginalPath:     path,
			LocalDateTime:    t0,
			IsTrashed:        trashed,
		}
	}
	stacked := func(a utils.TAsset, stackID string) utils.TAsset {
		a.Stack = &utils.TStack{ID: stackID}
		return a
	}

	tests := []struct {
		name         string
		trashed      []utils.TAsset
		active       []utils.TAsset
		wantToTrash  []string
		wantReplaced int
	}{
		{
			name: "trashing JPG in dirA cascades only to RAF in dirA and leaves dirB untouched",
			trashed: []utils.TAsset{
				asset("tA", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", true),
			},
			active: []utils.TAsset{
				asset("rA", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", false),
				asset("jB", "DSC_0001.JPG", "/photos/dirB/DSC_0001.JPG", false),
				asset("rB", "DSC_0001.RAF", "/photos/dirB/DSC_0001.RAF", false),
			},
			wantToTrash: []string{"rA"},
		},
		{
			name: "trashing duplicate JPG in same directory is skipped when an active copy stays in that directory",
			trashed: []utils.TAsset{
				asset("tA", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", true),
			},
			active: []utils.TAsset{
				asset("jA", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", false),
				asset("rA", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", false),
			},
			wantToTrash:  []string{},
			wantReplaced: 1,
		},
		{
			name: "trashing unstacked extra RAW (DNG) does not cascade to active JPG+NEF (stacked)",
			trashed: []utils.TAsset{
				asset("dTrashed", "DSC_0001.DNG", "/photos/dirA/DSC_0001.DNG", true),
			},
			active: []utils.TAsset{
				stacked(asset("j1", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", false), "s1"),
				stacked(asset("n1", "DSC_0001.NEF", "/photos/dirA/DSC_0001.NEF", false), "s1"),
			},
			wantToTrash: []string{},
		},
		{
			name: "trashing unstacked extra RAW (DNG) does not cascade to active JPG+NEF (even when not yet stacked)",
			trashed: []utils.TAsset{
				asset("dTrashed", "DSC_0001.DNG", "/photos/dirA/DSC_0001.DNG", true),
			},
			active: []utils.TAsset{
				asset("j1", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", false),
				asset("n1", "DSC_0001.NEF", "/photos/dirA/DSC_0001.NEF", false),
			},
			wantToTrash: []string{},
		},
		{
			name: "trashing only JPG with two active RAWs cascades only to the 1 paired RAW",
			trashed: []utils.TAsset{
				stacked(asset("jTrashed", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", true), "s1"),
			},
			active: []utils.TAsset{
				asset("d1", "DSC_0001.DNG", "/photos/dirA/DSC_0001.DNG", false),
				stacked(asset("n1", "DSC_0001.NEF", "/photos/dirA/DSC_0001.NEF", false), "s1"),
			},
			wantToTrash: []string{"n1"},
		},
		{
			name: "trashing PNG or ~2 edit does not cascade to base RAF",
			trashed: []utils.TAsset{
				asset("p1", "DSC_0001.PNG", "/photos/dirA/DSC_0001.PNG", true),
				asset("e1", "DSC_0001~2.JPG", "/photos/dirA/DSC_0001~2.JPG", true),
			},
			active: []utils.TAsset{
				asset("r1", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", false),
			},
			wantToTrash: []string{},
		},
		{
			name: "one-way cascade: trashing paired RAF leaves active JPG untouched (and does not count as replaced)",
			trashed: []utils.TAsset{
				stacked(asset("rTrashed", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", true), "s1"),
			},
			active: []utils.TAsset{
				stacked(asset("jActive", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", false), "s1"),
			},
			wantToTrash:  []string{},
			wantReplaced: 0,
		},
		{
			name: "one-way cascade: daily full sweep with unstacked trashed ARW and active JPG leaves JPG untouched",
			trashed: []utils.TAsset{
				asset("rTrashed", "DSC_0001.ARW", "/photos/dirA/DSC_0001.ARW", true),
			},
			active: []utils.TAsset{
				asset("jActive", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", false),
			},
			wantToTrash:  []string{},
			wantReplaced: 0,
		},
		{
			name: "active developed variant (HEIC) in same (dir, basename) suppresses cascade to RAW",
			trashed: []utils.TAsset{
				asset("jTrashed", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", true),
			},
			active: []utils.TAsset{
				asset("hActive", "DSC_0001.HEIC", "/photos/dirA/DSC_0001.HEIC", false),
				asset("rActive", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", false),
			},
			wantToTrash:  []string{},
			wantReplaced: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toTrash, _, replaced, err := findStackRelatedAssets(
				tt.trashed, tt.active, "", "", "", true, quietFixTrashLogger())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if replaced != tt.wantReplaced {
				t.Fatalf("replacedCount = %d, want %d", replaced, tt.wantReplaced)
			}
			if len(toTrash) != len(tt.wantToTrash) {
				t.Fatalf("marked %d assets (%v), want %d (%v)", len(toTrash), toTrash, len(tt.wantToTrash), tt.wantToTrash)
			}
			for _, id := range tt.wantToTrash {
				if _, ok := toTrash[id]; !ok {
					t.Fatalf("asset %s not marked for trash; got %v", id, toTrash)
				}
			}
		})
	}
}

func TestFindCompanionsToRestore(t *testing.T) {
	t0 := "2024-01-01T10:00:00.000000000Z"
	asset := func(id, fileName, path string, trashed bool) utils.TAsset {
		return utils.TAsset{
			ID:               id,
			OriginalFileName: fileName,
			OriginalPath:     path,
			LocalDateTime:    t0,
			IsTrashed:        trashed,
		}
	}
	stacked := func(a utils.TAsset, stackID string) utils.TAsset {
		a.Stack = &utils.TStack{ID: stackID}
		return a
	}

	tests := []struct {
		name           string
		restored       []utils.TAsset
		trashed        []utils.TAsset
		wantCompanions []string
		wantRestoredBy map[string]string
	}{
		{
			name:           "restored JPG co-restores trashed RAF in same directory",
			restored:       []utils.TAsset{asset("j1", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", false)},
			trashed:        []utils.TAsset{asset("r1", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", true)},
			wantCompanions: []string{"r1"},
			wantRestoredBy: map[string]string{"r1": "DSC_0001.JPG"},
		},
		{
			name:           "restored RAF co-restores trashed JPG in same directory (bidirectional)",
			restored:       []utils.TAsset{asset("r1", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", false)},
			trashed:        []utils.TAsset{asset("j1", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", true)},
			wantCompanions: []string{"j1"},
			wantRestoredBy: map[string]string{"j1": "DSC_0001.RAF"},
		},
		{
			name:     "does not co-restore across different directories",
			restored: []utils.TAsset{asset("jA", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", false)},
			trashed:  []utils.TAsset{asset("rB", "DSC_0001.RAF", "/photos/dirB/DSC_0001.RAF", true)},
		},
		{
			name:     "does not co-restore different basename (~2 edit)",
			restored: []utils.TAsset{asset("e1", "DSC_0001~2.JPG", "/photos/dirA/DSC_0001~2.JPG", false)},
			trashed:  []utils.TAsset{asset("r1", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", true)},
		},
		{
			name:     "does not co-restore RAW+RAW when RAF is restored and only DNG is in trash",
			restored: []utils.TAsset{asset("r1", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", false)},
			trashed:  []utils.TAsset{asset("d1", "DSC_0001.DNG", "/photos/dirA/DSC_0001.DNG", true)},
		},
		{
			name: "simultaneously restored JPG+RAF does not pull extra trashed copy from same directory",
			restored: []utils.TAsset{
				asset("j1", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", false),
				asset("r1", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", false),
			},
			trashed: []utils.TAsset{
				asset("j2", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", true),
				asset("r2", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", true),
			},
		},
		{
			name:     "unrelated trashed JPG in same bucket never steals trashed RAF from restored JPG",
			restored: []utils.TAsset{asset("j2", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", false)},
			trashed: []utils.TAsset{
				asset("j1", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", true),
				asset("r1", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF", true),
			},
			wantCompanions: []string{"r1"},
		},
		{
			name:     "prefers matching Stack.ID companion when multiple trashed RAWs exist",
			restored: []utils.TAsset{stacked(asset("j1", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG", false), "s1")},
			trashed: []utils.TAsset{
				asset("d1", "DSC_0001.DNG", "/photos/dirA/DSC_0001.DNG", true),
				stacked(asset("n1", "DSC_0001.NEF", "/photos/dirA/DSC_0001.NEF", true), "s1"),
			},
			wantCompanions: []string{"n1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, restoredBy, err := findCompanionsToRestore(
				tt.restored, tt.trashed, "", "", "", quietFixTrashLogger())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tt.wantCompanions) {
				t.Fatalf("got %d companions (%v), want %d (%v)", len(got), got, len(tt.wantCompanions), tt.wantCompanions)
			}
			for _, id := range tt.wantCompanions {
				if _, ok := got[id]; !ok {
					t.Fatalf("expected companion %s in %v", id, got)
				}
			}
			for id, wantTrigger := range tt.wantRestoredBy {
				if restoredBy[id] != wantTrigger {
					t.Fatalf("restoredBy[%s] = %q, want %q", id, restoredBy[id], wantTrigger)
				}
			}
		})
	}
}
