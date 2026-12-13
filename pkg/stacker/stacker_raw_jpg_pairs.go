/**************************************************************************************************
** Camera-developed + RAW 1-to-1 pairing rules (--raw-jpg-pairs / RAW_JPG_PAIRS).
** Enforces stacking strictly one camera-developed image (.jpg, .jpeg, .heic, .heif, .hif) with
** one camera RAW file sharing the exact same basename and OriginalPath directory.
**************************************************************************************************/

package stacker

import (
	"path/filepath"
	"strings"

	"github.com/majorfi/immich-stack/pkg/utils"
)

/**************************************************************************************************
** RawExtensions lists the standard camera RAW formats (including Fujifilm .raf).
** Shared across the stacker pairing filter and fix-trash orphaned-RAW cleanup.
**************************************************************************************************/
var RawExtensions = map[string]bool{
	".3fr": true, ".arw": true, ".cr2": true, ".cr3": true, ".crw": true,
	".dcr": true, ".dng": true, ".erf": true, ".fff": true, ".gpr": true,
	".iiq": true, ".kdc": true, ".mef": true, ".mos": true, ".mrw": true,
	".nef": true, ".nrw": true, ".orf": true, ".pef": true, ".raf": true,
	".raw": true, ".rw2": true, ".rwl": true, ".sr2": true, ".srf": true,
	".srw": true, ".x3f": true,
}

/**************************************************************************************************
** IsRAWExt reports whether ext (with leading dot, case-insensitive) is a known camera RAW format.
**************************************************************************************************/
func IsRAWExt(ext string) bool {
	return RawExtensions[strings.ToLower(ext)]
}

/**************************************************************************************************
** IsRAWFile reports whether fileName has a known camera RAW extension.
**************************************************************************************************/
func IsRAWFile(fileName string) bool {
	return IsRAWExt(filepath.Ext(fileName))
}

/**************************************************************************************************
** IsCameraDevelopedExt reports whether ext (with leading dot, case-insensitive) is a camera-
** developed image format eligible for 1-to-1 RAW pairing.
**************************************************************************************************/
func IsCameraDevelopedExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".jpg", ".jpeg", ".heic", ".heif", ".hif":
		return true
	default:
		return false
	}
}

/**************************************************************************************************
** IsCameraDevelopedFile reports whether fileName has a camera-developed image extension.
**************************************************************************************************/
func IsCameraDevelopedFile(fileName string) bool {
	return IsCameraDevelopedExt(filepath.Ext(fileName))
}

/**************************************************************************************************
** AssetDir returns the normalized directory portion of asset.OriginalPath using forward slashes,
** or an empty string if OriginalPath has no directory separator.
**************************************************************************************************/
func AssetDir(asset utils.TAsset) string {
	normalized := strings.ReplaceAll(asset.OriginalPath, "\\", "/")
	idx := strings.LastIndex(normalized, "/")
	if idx == -1 {
		return ""
	}
	return normalized[:idx]
}

/**************************************************************************************************
** AssetBasename returns the lowercased filename stem before the extension of
** asset.OriginalFileName, or an empty string if the filename has no extension or no stem.
**************************************************************************************************/
func AssetBasename(asset utils.TAsset) string {
	name := asset.OriginalFileName
	ext := filepath.Ext(name)
	if ext == "" || len(ext) == len(name) {
		return ""
	}
	return strings.ToLower(name[:len(name)-len(ext)])
}

type rawJpgBucketKey struct {
	dir      string
	basename string
}

/**************************************************************************************************
** PartitionRawJpgBuckets splits each StackBy criteria group into sub-buckets keyed by
** (OriginalPath directory, exact lowercased basename), keeping only camera-developed and RAW
** files while preserving deterministic bucket order and sortStack order within each bucket.
**
** Used directly by fix-trash Pass 2 (--trash-orphaned-raws) so that all RAWs in a (dir, basename)
** bucket with at least one camera-developed companion remain protected even when multiple RAW
** formats (e.g. .nef and .dng) coexist alongside one .jpg.
**************************************************************************************************/
func PartitionRawJpgBuckets(stacks [][]utils.TAsset) [][]utils.TAsset {
	result := make([][]utils.TAsset, 0, len(stacks))
	for _, stack := range stacks {
		bucketOrder := make([]rawJpgBucketKey, 0)
		buckets := make(map[rawJpgBucketKey][]utils.TAsset)

		for _, asset := range stack {
			if !IsCameraDevelopedFile(asset.OriginalFileName) && !IsRAWFile(asset.OriginalFileName) {
				continue
			}
			base := AssetBasename(asset)
			if base == "" {
				continue
			}
			key := rawJpgBucketKey{
				dir:      AssetDir(asset),
				basename: base,
			}
			if _, exists := buckets[key]; !exists {
				bucketOrder = append(bucketOrder, key)
			}
			buckets[key] = append(buckets[key], asset)
		}

		for _, key := range bucketOrder {
			result = append(result, buckets[key])
		}
	}
	return result
}

type indexedAsset struct {
	asset utils.TAsset
	idx   int
}

/**************************************************************************************************
** FilterRawJpgPairs refines StackBy output into strict 1-to-1 camera-developed + RAW stacks:
**   - Partitioned by (OriginalPath directory, exact basename) via PartitionRawJpgBuckets.
**   - Never stacks developed+developed or RAW+RAW or singletons.
**   - Pairs deterministically within each bucket:
**       1. Existing Immich stack pairs (same non-empty Stack.ID) — keeps stacks stable across
**          runs and preserves actual stack partners during fix-trash Pass 1.
**       2. Active-with-active pairs — prevents an unstacked trashed extra RAW from pairing with
**          an active JPG when an active RAW is available in the same folder.
**       3. Remaining developed+RAW pairs (e.g. trashed JPG paired with active RAW).
**   - Preserves sortStack's parent/child ordering within each emitted pair.
**************************************************************************************************/
func FilterRawJpgPairs(stacks [][]utils.TAsset) [][]utils.TAsset {
	buckets := PartitionRawJpgBuckets(stacks)
	filtered := make([][]utils.TAsset, 0, len(buckets))

	for _, bucket := range buckets {
		developed := make([]indexedAsset, 0)
		raws := make([]indexedAsset, 0)
		for idx, asset := range bucket {
			if IsCameraDevelopedFile(asset.OriginalFileName) {
				developed = append(developed, indexedAsset{asset: asset, idx: idx})
			} else if IsRAWFile(asset.OriginalFileName) {
				raws = append(raws, indexedAsset{asset: asset, idx: idx})
			}
		}

		if len(developed) == 0 || len(raws) == 0 {
			continue
		}

		usedDev := make([]bool, len(developed))
		usedRaw := make([]bool, len(raws))

		emitPair := func(di, ri int) {
			usedDev[di] = true
			usedRaw[ri] = true
			d := developed[di]
			r := raws[ri]
			if d.idx < r.idx {
				filtered = append(filtered, []utils.TAsset{d.asset, r.asset})
			} else {
				filtered = append(filtered, []utils.TAsset{r.asset, d.asset})
			}
		}

		// Pass 1: preserve existing Immich stack pairs (same non-empty Stack.ID).
		for di, d := range developed {
			if d.asset.Stack == nil || d.asset.Stack.ID == "" {
				continue
			}
			for ri, r := range raws {
				if usedRaw[ri] || r.asset.Stack == nil || r.asset.Stack.ID != d.asset.Stack.ID {
					continue
				}
				emitPair(di, ri)
				break
			}
		}

		// Pass 2: pair active developed assets with active RAW assets.
		for di, d := range developed {
			if usedDev[di] || d.asset.IsTrashed {
				continue
			}
			for ri, r := range raws {
				if usedRaw[ri] || r.asset.IsTrashed {
					continue
				}
				emitPair(di, ri)
				break
			}
		}

		// Pass 3: pair any remaining developed and RAW assets (e.g., trashed + active).
		for di := range developed {
			if usedDev[di] {
				continue
			}
			for ri := range raws {
				if usedRaw[ri] {
					continue
				}
				emitPair(di, ri)
				break
			}
		}
	}

	return filtered
}
