/**************************************************************************************************
** Pure decision logic for the fix-trash command: given trashed and active assets, decide
** which active assets should follow their stack members into the trash. No API calls here,
** so everything is unit-testable with plain fixtures.
**************************************************************************************************/

package main

import (
	"io"
	"time"

	"github.com/majorfi/immich-stack/pkg/stacker"
	"github.com/majorfi/immich-stack/pkg/utils"
	"github.com/sirupsen/logrus"
)

/**************************************************************************************************
** hasActiveCopy reports whether a trashed asset still has an active copy of the same file:
** same OriginalFileName and same capture time. Trashing one duplicate must not cascade to
** the surviving copy or its companions, so such trashed assets never become triggers.
** File-system timestamps are deliberately not compared: recycled filenames from unrelated
** photos would look like replacements, and equal-timestamp duplicates would not.
**
** @param trashed - The trashed asset to check
** @param activeByFilename - Active assets indexed by OriginalFileName
** @param sameDirOnly - When true (--raw-jpg-pairs), only count active copies in the same
**                      OriginalPath directory as trashed
** @return bool - True if an active copy of the same photo exists
**************************************************************************************************/
func hasActiveCopy(trashed utils.TAsset, activeByFilename map[string][]utils.TAsset, sameDirOnly bool) bool {
	trashedDir := ""
	if sameDirOnly {
		trashedDir = stacker.AssetDir(trashed)
	}
	for _, active := range activeByFilename[trashed.OriginalFileName] {
		if sameDirOnly && stacker.AssetDir(active) != trashedDir {
			continue
		}
		if sameCaptureTime(active.LocalDateTime, trashed.LocalDateTime) {
			return true
		}
	}
	return false
}

/**************************************************************************************************
** sameCaptureTime compares two capture times with a one-second tolerance: two uploads of
** the same photo can drift in sub-second precision (a stripped SubSecTimeOriginal), and
** such near-equal copies share a grouping bucket, so missing them would cascade the
** surviving copy. Unparseable values only match on exact string equality.
**
** @param a - First LocalDateTime value
** @param b - Second LocalDateTime value
** @return bool - True if both refer to the same capture time
**************************************************************************************************/
func sameCaptureTime(a, b string) bool {
	if a == b {
		return true
	}
	timeA, errA := time.Parse(time.RFC3339Nano, a)
	timeB, errB := time.Parse(time.RFC3339Nano, b)
	if errA != nil || errB != nil {
		return false
	}
	diff := timeA.Sub(timeB)
	if diff < 0 {
		diff = -diff
	}
	return diff <= time.Second
}

type dirBasenameKey struct {
	dir      string
	basename string
}

/**************************************************************************************************
** hasActiveDevelopedCopyInBucket reports whether an active camera-developed asset already exists
** in the same (OriginalPath dir, exact basename) bucket with the same capture time. Used when
** --raw-jpg-pairs is enabled so case or developed-extension variants (e.g. .JPG vs .jpg/.HEIC) in
** the same folder also suppress cascading to the paired RAW.
**************************************************************************************************/
func hasActiveDevelopedCopyInBucket(trashed utils.TAsset, activeDevByBucket map[dirBasenameKey][]utils.TAsset) bool {
	key := dirBasenameKey{
		dir:      stacker.AssetDir(trashed),
		basename: stacker.AssetBasename(trashed),
	}
	if key.basename == "" {
		return false
	}
	for _, active := range activeDevByBucket[key] {
		if sameCaptureTime(active.LocalDateTime, trashed.LocalDateTime) {
			return true
		}
	}
	return false
}

/**************************************************************************************************
** findStackRelatedAssets finds the active assets that would stack with a trashed asset and
** should therefore follow it into the trash. Trashed assets that still have an active copy
** (same filename and capture time) are excluded first, then a single StackBy run over the
** remaining trashed assets plus all active assets yields the groups to cascade.
**
** When rawJpgPairs is true, cascading is strictly ONE-WAY (camera-developed -> RAW only):
** trashed RAW (or other non-camera-developed) assets never act as triggers and active developed
** assets are never marked for trash.
**
** @param trashedAssets - Assets currently in the trash
** @param activeAssets - Assets not in the trash
** @param criteria - Stacking criteria JSON (empty = defaults)
** @param parentFilenamePromote - Parent promotion list (shared with the stacker command)
** @param parentExtPromote - Extension promotion list (shared with the stacker command)
** @param rawJpgPairs - Enforce 1-to-1 camera-developed + RAW pairing and one-way cascading
** @param logger - For debug traces
** @return map[string]utils.TAsset - Active assets to trash, by ID
** @return map[string]string - Trashed filename that triggered each asset, by ID
** @return int - Number of trashed assets skipped as replaced
** @return error - Any error from the stacker
**************************************************************************************************/
func findStackRelatedAssets(
	trashedAssets []utils.TAsset,
	activeAssets []utils.TAsset,
	criteria string,
	parentFilenamePromote string,
	parentExtPromote string,
	rawJpgPairs bool,
	logger *logrus.Logger,
) (map[string]utils.TAsset, map[string]string, int, error) {
	assetsToTrash := make(map[string]utils.TAsset)
	triggeredBy := make(map[string]string)

	activeByFilename := make(map[string][]utils.TAsset)
	var activeDevByBucket map[dirBasenameKey][]utils.TAsset
	if rawJpgPairs {
		activeDevByBucket = make(map[dirBasenameKey][]utils.TAsset)
	}
	for _, asset := range activeAssets {
		activeByFilename[asset.OriginalFileName] = append(activeByFilename[asset.OriginalFileName], asset)
		if rawJpgPairs && stacker.IsCameraDevelopedFile(asset.OriginalFileName) {
			if base := stacker.AssetBasename(asset); base != "" {
				key := dirBasenameKey{dir: stacker.AssetDir(asset), basename: base}
				activeDevByBucket[key] = append(activeDevByBucket[key], asset)
			}
		}
	}

	replacedCount := 0
	triggers := make([]utils.TAsset, 0, len(trashedAssets))
	for _, trashed := range trashedAssets {
		if rawJpgPairs && !stacker.IsCameraDevelopedFile(trashed.OriginalFileName) {
			logger.Debugf("  ⏭️  Skipping %s - non-developed files do not cascade under --raw-jpg-pairs", trashed.OriginalFileName)
			continue
		}
		if hasActiveCopy(trashed, activeByFilename, rawJpgPairs) || (rawJpgPairs && hasActiveDevelopedCopyInBucket(trashed, activeDevByBucket)) {
			logger.Debugf("  🔄 Skipping %s - an active copy with the same capture time exists", trashed.OriginalFileName)
			replacedCount++
			continue
		}
		triggers = append(triggers, trashed)
	}
	if len(triggers) == 0 {
		return assetsToTrash, triggeredBy, replacedCount, nil
	}

	/**********************************************************************************************
	** One StackBy run over trashed + active assets replaces the previous per-trashed-asset
	** loop: groups only depend on key equality and time buckets, so the combined run yields
	** the same cascades in a single pass. The stacker's own logging is silenced because only
	** the grouping result matters here.
	**********************************************************************************************/
	combined := make([]utils.TAsset, 0, len(triggers)+len(activeAssets))
	combined = append(combined, triggers...)
	combined = append(combined, activeAssets...)

	quietLogger := logrus.New()
	quietLogger.SetOutput(io.Discard)
	stacks, err := stacker.StackBy(combined, criteria, parentFilenamePromote, parentExtPromote, quietLogger)
	if err != nil {
		return nil, nil, replacedCount, err
	}
	if rawJpgPairs {
		stacks = stacker.FilterRawJpgPairs(stacks)
	}

	/**********************************************************************************************
	** Within combined, trashed assets are the triggers: activeAssets are non-trashed by contract
	** and replaced (or non-developed, under rawJpgPairs) trashed assets were excluded above.
	**********************************************************************************************/
	for _, stack := range stacks {
		triggerName := ""
		for _, asset := range stack {
			if asset.IsTrashed && (!rawJpgPairs || stacker.IsCameraDevelopedFile(asset.OriginalFileName)) {
				triggerName = asset.OriginalFileName
				break
			}
		}
		if triggerName == "" {
			continue
		}
		for _, asset := range stack {
			if asset.IsTrashed {
				continue
			}
			if rawJpgPairs && !stacker.IsRAWFile(asset.OriginalFileName) {
				continue
			}
			if asset.IsArchived {
				logger.Debugf("  ⏭️  Keeping archived asset %s (archived assets are never trashed)", asset.OriginalFileName)
				continue
			}
			assetsToTrash[asset.ID] = asset
			triggeredBy[asset.ID] = triggerName
			logger.Debugf("  ➡️  %s (active → will trash, stacks with %s)", asset.OriginalFileName, triggerName)
		}
	}
	return assetsToTrash, triggeredBy, replacedCount, nil
}

/**************************************************************************************************
** findCompanionsToRestore finds trashed opposite-category companions (developed <-> RAW) that
** pair 1-to-1 with user-restored assets in the same (OriginalPath dir, exact basename) bucket
** under the configured capture criteria. Used by bidirectional restore in fast trash polling when
** --raw-jpg-pairs is enabled.
**
** @param restoredAssets - Active (!IsTrashed) assets just restored from trash by the user
** @param trashedAssets - Assets currently remaining in trash (IsTrashed)
** @param criteria - Stacking criteria JSON (empty = defaults)
** @param parentFilenamePromote - Parent promotion list
** @param parentExtPromote - Extension promotion list
** @param logger - For debug traces
** @return map[string]utils.TAsset - Trashed companions to co-restore, by ID
** @return map[string]string - Restored filename that triggered each co-restore, by ID
** @return error - Any error from the stacker
**************************************************************************************************/
func findCompanionsToRestore(
	restoredAssets []utils.TAsset,
	trashedAssets []utils.TAsset,
	criteria string,
	parentFilenamePromote string,
	parentExtPromote string,
	logger *logrus.Logger,
) (map[string]utils.TAsset, map[string]string, error) {
	companions := make(map[string]utils.TAsset)
	restoredBy := make(map[string]string)

	eligibleRestored := make([]utils.TAsset, 0, len(restoredAssets))
	for _, a := range restoredAssets {
		if !a.IsTrashed && (stacker.IsCameraDevelopedFile(a.OriginalFileName) || stacker.IsRAWFile(a.OriginalFileName)) {
			eligibleRestored = append(eligibleRestored, a)
		}
	}
	eligibleTrashed := make([]utils.TAsset, 0, len(trashedAssets))
	for _, a := range trashedAssets {
		if a.IsTrashed && (stacker.IsCameraDevelopedFile(a.OriginalFileName) || stacker.IsRAWFile(a.OriginalFileName)) {
			eligibleTrashed = append(eligibleTrashed, a)
		}
	}
	if len(eligibleRestored) == 0 || len(eligibleTrashed) == 0 {
		return companions, restoredBy, nil
	}

	combined := make([]utils.TAsset, 0, len(eligibleRestored)+len(eligibleTrashed))
	combined = append(combined, eligibleRestored...)
	combined = append(combined, eligibleTrashed...)

	quietLogger := logrus.New()
	quietLogger.SetOutput(io.Discard)
	stacks, err := stacker.StackBy(combined, criteria, parentFilenamePromote, parentExtPromote, quietLogger)
	if err != nil {
		return nil, nil, err
	}

	buckets := stacker.PartitionRawJpgBuckets(stacks)
	for _, bucket := range buckets {
		restoredDev := 0
		restoredRaw := 0
		for _, a := range bucket {
			if a.IsTrashed {
				continue
			}
			if stacker.IsCameraDevelopedFile(a.OriginalFileName) {
				restoredDev++
			} else if stacker.IsRAWFile(a.OriginalFileName) {
				restoredRaw++
			}
		}

		needTrashedRaw := restoredDev > restoredRaw
		needTrashedDev := restoredRaw > restoredDev
		if !needTrashedRaw && !needTrashedDev {
			continue
		}

		candidateBucket := make([]utils.TAsset, 0, len(bucket))
		for _, a := range bucket {
			if !a.IsTrashed {
				candidateBucket = append(candidateBucket, a)
				continue
			}
			if needTrashedRaw && stacker.IsRAWFile(a.OriginalFileName) {
				candidateBucket = append(candidateBucket, a)
			} else if needTrashedDev && stacker.IsCameraDevelopedFile(a.OriginalFileName) {
				candidateBucket = append(candidateBucket, a)
			}
		}

		pairs := stacker.FilterRawJpgPairs([][]utils.TAsset{candidateBucket})
		for _, pair := range pairs {
			if len(pair) != 2 {
				continue
			}
			if pair[0].IsTrashed == pair[1].IsTrashed {
				continue
			}
			var trigger, companion utils.TAsset
			if !pair[0].IsTrashed {
				trigger, companion = pair[0], pair[1]
			} else {
				trigger, companion = pair[1], pair[0]
			}
			companions[companion.ID] = companion
			restoredBy[companion.ID] = trigger.OriginalFileName
			logger.Debugf("  ♻️  %s (in trash → will co-restore with %s)", companion.OriginalFileName, trigger.OriginalFileName)
		}
	}

	return companions, restoredBy, nil
}
