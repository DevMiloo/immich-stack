package main

import (
	"testing"

	"github.com/majorfi/immich-stack/pkg/utils"
)

func TestIsRAWFile(t *testing.T) {
	tests := []struct {
		fileName string
		want     bool
	}{
		{fileName: "L1001336.dng", want: true},
		{fileName: "IMG_0001.NEF", want: true},
		{fileName: "shot.arw", want: true},
		{fileName: "shot.cr3", want: true},
		{fileName: "photo.jpg", want: false},
		{fileName: "photo.heic", want: false},
		{fileName: "photo.png", want: false},
		{fileName: "clip.mov", want: false},
		{fileName: "noext", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.fileName, func(t *testing.T) {
			if got := isRAWFile(tt.fileName); got != tt.want {
				t.Fatalf("isRAWFile(%q) = %v, want %v", tt.fileName, got, tt.want)
			}
		})
	}
}

func TestFindOrphanedRAWs(t *testing.T) {
	t0 := "2024-01-01T10:00:00.000000000Z"
	asset := func(id, fileName string) utils.TAsset {
		return utils.TAsset{ID: id, OriginalFileName: fileName, LocalDateTime: t0}
	}
	stackedAsset := func(id, fileName, stackID string) utils.TAsset {
		a := asset(id, fileName)
		a.Stack = &utils.TStack{ID: stackID}
		return a
	}
	archivedAsset := func(id, fileName string) utils.TAsset {
		a := asset(id, fileName)
		a.IsArchived = true
		return a
	}
	leicaCriteria := `{"mode":"advanced","groups":[{"operator":"AND","criteria":[{"key":"originalFileName","regex":{"key":"^(?:L|DO0)(\\d+)","index":1}},{"key":"localDateTime","delta":{"milliseconds":1000}}]}]}`

	tests := []struct {
		name             string
		active           []utils.TAsset
		criteria         string
		orphanExtensions string
		wantOrphans      []string
		wantKept         int
	}{
		{
			name:        "lone DNG is orphaned",
			active:      []utils.TAsset{asset("d1", "L1001336.dng")},
			wantOrphans: []string{"d1"},
		},
		{
			name:        "lone NEF is orphaned (any RAW format)",
			active:      []utils.TAsset{asset("n1", "IMG_0001.nef")},
			wantOrphans: []string{"n1"},
		},
		{
			name: "DNG with JPG companion is kept",
			active: []utils.TAsset{
				asset("d1", "IMG_1234.dng"),
				asset("j1", "IMG_1234.jpg"),
			},
			wantOrphans: []string{},
		},
		{
			name: "DNG with HEIC companion is kept",
			active: []utils.TAsset{
				asset("d1", "IMG_1234.dng"),
				asset("h1", "IMG_1234.heic"),
			},
			wantOrphans: []string{},
		},
		{
			name: "all-RAW group: every member is orphaned",
			active: []utils.TAsset{
				asset("d1", "IMG_1234~1.dng"),
				asset("d2", "IMG_1234~2.dng"),
			},
			wantOrphans: []string{"d1", "d2"},
		},
		{
			name: "RAW in an Immich stack with a developed file is kept",
			active: []utils.TAsset{
				stackedAsset("d1", "L1001336.dng", "stack-1"),
				stackedAsset("j1", "UNRELATED.jpg", "stack-1"),
			},
			wantOrphans: []string{},
			wantKept:    1,
		},
		{
			name: "RAW in an all-RAW Immich stack is still orphaned",
			active: []utils.TAsset{
				stackedAsset("d1", "L1001336.dng", "stack-1"),
				stackedAsset("n1", "UNRELATED.nef", "stack-1"),
			},
			wantOrphans: []string{"d1", "n1"},
		},
		{
			name:        "developed files alone are never flagged",
			active:      []utils.TAsset{asset("j1", "IMG_1234.jpg"), asset("h1", "OTHER.heic")},
			wantOrphans: []string{},
		},
		{
			// With default criteria, Leica DNG+JPG variants have different base names, so
			// the DNG counts as orphaned. The regex criteria below is what pairs them.
			name: "Leica pair with default criteria is not matched",
			active: []utils.TAsset{
				asset("d1", "L1001336.dng"),
				asset("j1", "DO01001336.jpg"),
			},
			wantOrphans: []string{"d1"},
		},
		{
			name: "Leica pair grouped via regex criteria is kept",
			active: []utils.TAsset{
				asset("d1", "L1001336.dng"),
				asset("j1", "DO01001336.jpg"),
			},
			criteria:    leicaCriteria,
			wantOrphans: []string{},
		},
		{
			name:             "extension restriction: lone NEF is not a candidate",
			active:           []utils.TAsset{asset("n1", "DSC_0118.nef")},
			orphanExtensions: "dng",
			wantOrphans:      []string{},
		},
		{
			name:             "extension restriction: lone uppercase DNG still flagged",
			active:           []utils.TAsset{asset("d1", "L1001336.DNG")},
			orphanExtensions: "dng",
			wantOrphans:      []string{"d1"},
		},
		{
			// The NEF shares the group but is not a developed companion: the DNG stays
			// orphaned, and the NEF itself is protected by the restriction.
			name: "extension restriction: all-RAW group flags only allowed extensions",
			active: []utils.TAsset{
				asset("d1", "IMG_1234.dng"),
				asset("n1", "IMG_1234.nef"),
			},
			orphanExtensions: "dng",
			wantOrphans:      []string{"d1"},
		},
		{
			name:             "extension restriction: accepts dots and mixed case",
			active:           []utils.TAsset{asset("d1", "L1001336.dng"), asset("n1", "DSC_0001.nef")},
			orphanExtensions: ".DNG, NEF",
			wantOrphans:      []string{"d1", "n1"},
		},
		{
			name:             "extension restriction: unknown entries are ignored",
			active:           []utils.TAsset{asset("d1", "L1001336.dng"), asset("j1", "OTHER.jpg")},
			orphanExtensions: "jpg,bogus,dng",
			wantOrphans:      []string{"d1"},
		},
		{
			name:             "extension restriction: all entries invalid disables the pass",
			active:           []utils.TAsset{asset("d1", "L1001336.dng")},
			orphanExtensions: "jpg,bogus",
			wantOrphans:      []string{},
		},
		{
			// Narrow criteria must not turn unevaluated RAWs into orphans: this pair does
			// not match the BURST regex, so nothing can be concluded about companions.
			name: "criteria that cannot evaluate a RAW never flag it",
			active: []utils.TAsset{
				asset("d1", "IMG_1234.dng"),
				asset("j1", "IMG_1234.jpg"),
			},
			criteria:    `[{"key":"originalFileName","regex":{"key":"BURST(\\d+)","index":1}}]`,
			wantOrphans: []string{},
		},
		{
			name: "criteria-matched lone RAW is still flagged under narrow criteria",
			active: []utils.TAsset{
				asset("d1", "BURST001.dng"),
				asset("j1", "IMG_1234.jpg"),
			},
			criteria:    `[{"key":"originalFileName","regex":{"key":"BURST(\\d+)","index":1}}]`,
			wantOrphans: []string{"d1"},
		},
		{
			// An empty LocalDateTime makes the AND expression unevaluable for the pair:
			// the DNG must be protected, not flagged.
			name: "empty capture time under time criteria never flags the RAW",
			active: []utils.TAsset{
				{ID: "d1", OriginalFileName: "L1001336.dng"},
				{ID: "j1", OriginalFileName: "DO01001336.jpg"},
			},
			criteria:    leicaCriteria,
			wantOrphans: []string{},
		},
		{
			// mergeTimeBasedGroups drops timeless assets from merged buckets, so this DNG
			// lands in no group despite its companion — the time-evaluability gate in
			// MatchedAssetIDs must keep it out of the candidates.
			name: "empty capture time under default criteria never flags the RAW",
			active: []utils.TAsset{
				{ID: "d1", OriginalFileName: "IMG_1234.dng"},
				asset("j1", "IMG_1234.jpg"),
			},
			wantOrphans: []string{},
		},
		{
			name: "archived developed companion protects the RAW",
			active: []utils.TAsset{
				asset("d1", "IMG_1234.dng"),
				archivedAsset("j1", "IMG_1234.jpg"),
			},
			wantOrphans: []string{},
		},
		{
			name:        "archived RAW is never flagged",
			active:      []utils.TAsset{archivedAsset("d1", "L1001336.dng")},
			wantOrphans: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orphans, kept, err := findOrphanedRAWs(tt.active, tt.criteria, "", "", tt.orphanExtensions, false, quietFixTrashLogger())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if kept != tt.wantKept {
				t.Fatalf("kept = %d, want %d", kept, tt.wantKept)
			}
			if len(orphans) != len(tt.wantOrphans) {
				t.Fatalf("found %d orphans (%v), want %d (%v)", len(orphans), orphans, len(tt.wantOrphans), tt.wantOrphans)
			}
			for _, id := range tt.wantOrphans {
				if _, ok := orphans[id]; !ok {
					t.Fatalf("asset %s not flagged as orphan; got %v", id, orphans)
				}
			}
		})
	}
}

func TestFindOrphanedRAWsInvalidCriteria(t *testing.T) {
	_, _, err := findOrphanedRAWs(
		[]utils.TAsset{{ID: "d1", OriginalFileName: "a.dng"}},
		`{"mode":"advanced"}`, "", "", "", false, quietFixTrashLogger())
	if err == nil {
		t.Fatal("expected an error for advanced criteria without groups or expression")
	}
}

func TestFindOrphanedRAWsRawJpgPairs(t *testing.T) {
	t0 := "2024-01-01T10:00:00.000000000Z"
	asset := func(id, fileName, path string) utils.TAsset {
		return utils.TAsset{
			ID:               id,
			OriginalFileName: fileName,
			OriginalPath:     path,
			LocalDateTime:    t0,
		}
	}

	tests := []struct {
		name        string
		active      []utils.TAsset
		wantOrphans []string
	}{
		{
			name: "RAF in dirA is orphaned when matching JPG is only in dirB",
			active: []utils.TAsset{
				asset("rA", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF"),
				asset("jB", "DSC_0001.JPG", "/photos/dirB/DSC_0001.JPG"),
			},
			wantOrphans: []string{"rA"},
		},
		{
			name: "RAF with only ~2 JPG (different basename) or PNG (non-camera-developed) is orphaned",
			active: []utils.TAsset{
				asset("r1", "DSC_0001.RAF", "/photos/dirA/DSC_0001.RAF"),
				asset("e1", "DSC_0001~2.JPG", "/photos/dirA/DSC_0001~2.JPG"),
				asset("p1", "DSC_0001.PNG", "/photos/dirA/DSC_0001.PNG"),
			},
			wantOrphans: []string{"r1"},
		},
		{
			name: "extra RAW (DNG) in same directory as JPG+NEF is protected and not flagged as orphaned",
			active: []utils.TAsset{
				asset("j1", "DSC_0001.JPG", "/photos/dirA/DSC_0001.JPG"),
				asset("n1", "DSC_0001.NEF", "/photos/dirA/DSC_0001.NEF"),
				asset("d1", "DSC_0001.DNG", "/photos/dirA/DSC_0001.DNG"),
			},
			wantOrphans: []string{},
		},
		{
			name: "HEIC/HIF companion in same directory protects RAF",
			active: []utils.TAsset{
				asset("h1", "DSCF0001.HIF", "/photos/dirA/DSCF0001.HIF"),
				asset("r1", "DSCF0001.RAF", "/photos/dirA/DSCF0001.RAF"),
			},
			wantOrphans: []string{},
		},
		{
			name: "all-RAW bucket (NEF+DNG, no developed file) flags both as orphaned",
			active: []utils.TAsset{
				asset("n1", "DSC_0001.NEF", "/photos/dirA/DSC_0001.NEF"),
				asset("d1", "DSC_0001.DNG", "/photos/dirA/DSC_0001.DNG"),
			},
			wantOrphans: []string{"n1", "d1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orphans, _, err := findOrphanedRAWs(tt.active, "", "", "", "", true, quietFixTrashLogger())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(orphans) != len(tt.wantOrphans) {
				t.Fatalf("found %d orphans (%v), want %d (%v)", len(orphans), orphans, len(tt.wantOrphans), tt.wantOrphans)
			}
			for _, id := range tt.wantOrphans {
				if _, ok := orphans[id]; !ok {
					t.Fatalf("asset %s not flagged as orphan; got %v", id, orphans)
				}
			}
		})
	}
}
