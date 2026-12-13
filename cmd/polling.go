/**************************************************************************************************
** Lightweight incremental polling loop for large libraries (e.g. 100k+ assets).
** Runs fast, targeted trash checks (TRASH_POLL_INTERVAL) and fast new-upload stacking checks
** (NEW_ASSETS_POLL_INTERVAL) between periodic full-library sweeps (CRON_INTERVAL).
**************************************************************************************************/

package main

import (
	"sort"
	"time"

	"github.com/majorfi/immich-stack/pkg/immich"
	"github.com/majorfi/immich-stack/pkg/stacker"
	"github.com/majorfi/immich-stack/pkg/utils"
	"github.com/sirupsen/logrus"
)

const (
	// captureWindowPadding absorbs all possible timezone offsets (+/-14h) between Immich's
	// LocalDateTime and UTC dateTimeOriginal plus small capture-time deltas.
	captureWindowPadding = 25 * time.Hour

	// recentAssetOverlap guards against small clock skew between the container and Immich when
	// querying createdAfter on /search/metadata.
	recentAssetOverlap = 2 * time.Minute
)

type userPollState struct {
	ownerID          string
	userLabel        string
	seenTrashed      map[string]bool
	seenRecent       map[string]bool
	lastNewAssetPoll time.Time
}

/**************************************************************************************************
** diffNewAssets returns assets in current whose IDs are not present in seen, along with a fresh
** seen map containing exactly the IDs currently in current (pruning old IDs so memory stays
** bounded).
**************************************************************************************************/
func diffNewAssets(current []utils.TAsset, seen map[string]bool) ([]utils.TAsset, map[string]bool) {
	updatedSeen := make(map[string]bool, len(current))
	var newlySeen []utils.TAsset
	for _, asset := range current {
		updatedSeen[asset.ID] = true
		if !seen[asset.ID] {
			newlySeen = append(newlySeen, asset)
		}
	}
	return newlySeen, updatedSeen
}

/**************************************************************************************************
** diffTrashChanges compares current trashed assets against previous seenTrashed IDs and returns:
**   - newlyTrashed: assets in current that were not in seen
**   - disappearedIDs: sorted IDs that were in seen but are no longer in current (candidates for
**                     restore vs. permanent-delete inspection)
**   - updatedSeen: fresh set of IDs currently in current
**************************************************************************************************/
func diffTrashChanges(current []utils.TAsset, seen map[string]bool) ([]utils.TAsset, []string, map[string]bool) {
	newlyTrashed, updatedSeen := diffNewAssets(current, seen)
	var disappeared []string
	for id := range seen {
		if !updatedSeen[id] {
			disappeared = append(disappeared, id)
		}
	}
	sort.Strings(disappeared)
	return newlyTrashed, disappeared, updatedSeen
}

/**************************************************************************************************
** filterCameraDevelopedAssets returns only assets with a camera-developed image extension.
**************************************************************************************************/
func filterCameraDevelopedAssets(assets []utils.TAsset) []utils.TAsset {
	out := make([]utils.TAsset, 0, len(assets))
	for _, a := range assets {
		if stacker.IsCameraDevelopedFile(a.OriginalFileName) {
			out = append(out, a)
		}
	}
	return out
}

/**************************************************************************************************
** removeAssetsByIDMap filters out any assets whose ID exists in removeSet.
**************************************************************************************************/
func removeAssetsByIDMap(assets []utils.TAsset, removeSet map[string]utils.TAsset) []utils.TAsset {
	if len(removeSet) == 0 || len(assets) == 0 {
		return assets
	}
	out := make([]utils.TAsset, 0, len(assets))
	for _, a := range assets {
		if _, drop := removeSet[a.ID]; !drop {
			out = append(out, a)
		}
	}
	return out
}

/**************************************************************************************************
** filterStacksContainingAny returns only stacks that include at least one asset whose ID is in
** targetIDs. Used during fast incremental polling so we only enrich and process stacks touched
** by newly uploaded or restored files.
**************************************************************************************************/
func filterStacksContainingAny(stacks [][]utils.TAsset, targetIDs map[string]bool) [][]utils.TAsset {
	if len(targetIDs) == 0 {
		return nil
	}
	result := make([][]utils.TAsset, 0)
	for _, stack := range stacks {
		for _, asset := range stack {
			if targetIDs[asset.ID] {
				result = append(result, stack)
				break
			}
		}
	}
	return result
}

/**************************************************************************************************
** filterBasenameMatchingAssets returns the subset of candidates sharing a lowercased basename
** with at least one asset in triggers. Keeps targeted stack enrichment to a handful of assets
** even when a single capture-time day contains thousands of photos.
**************************************************************************************************/
func filterBasenameMatchingAssets(candidates []utils.TAsset, triggers []utils.TAsset) []utils.TAsset {
	basenames := make(map[string]bool, len(triggers))
	for _, t := range triggers {
		if base := stacker.AssetBasename(t); base != "" {
			basenames[base] = true
		}
	}
	if len(basenames) == 0 {
		return nil
	}
	matched := make([]utils.TAsset, 0)
	for _, c := range candidates {
		if basenames[stacker.AssetBasename(c)] {
			matched = append(matched, c)
		}
	}
	return matched
}

/**************************************************************************************************
** mergeAssetsByID returns base plus any assets from extra not already present in base.
**************************************************************************************************/
func mergeAssetsByID(base, extra []utils.TAsset) []utils.TAsset {
	seen := make(map[string]bool, len(base))
	out := make([]utils.TAsset, 0, len(base)+len(extra))
	for _, a := range base {
		seen[a.ID] = true
		out = append(out, a)
	}
	for _, a := range extra {
		if !seen[a.ID] {
			seen[a.ID] = true
			out = append(out, a)
		}
	}
	return out
}

/**************************************************************************************************
** applyEnrichedStacks copies non-nil Stack pointers from enrichedAssets onto matching IDs in
** target (in-place on a shallow slice copy).
**************************************************************************************************/
func applyEnrichedStacks(target []utils.TAsset, enrichedAssets []utils.TAsset) []utils.TAsset {
	byID := make(map[string]*utils.TStack, len(enrichedAssets))
	for _, a := range enrichedAssets {
		if a.Stack != nil {
			byID[a.ID] = a.Stack
		}
	}
	if len(byID) == 0 {
		return target
	}
	out := make([]utils.TAsset, len(target))
	copy(out, target)
	for i := range out {
		if st, ok := byID[out[i].ID]; ok {
			out[i].Stack = st
		}
	}
	return out
}

/**************************************************************************************************
** nextScheduleWake returns the earliest non-zero deadline among candidates.
**************************************************************************************************/
func nextScheduleWake(deadlines ...time.Time) time.Time {
	var earliest time.Time
	for _, d := range deadlines {
		if d.IsZero() {
			continue
		}
		if earliest.IsZero() || d.Before(earliest) {
			earliest = d
		}
	}
	return earliest
}

/**************************************************************************************************
** seedUserPollState initializes per-user polling state after an initial full sweep: records
** current trashed IDs so already-handled trash items do not re-trigger, and sets the watermark
** for incremental new-asset queries.
**************************************************************************************************/
func seedUserPollState(key string, ownerID string, userLabel string, sweepStart time.Time, logger *logrus.Logger) *userPollState {
	state := &userPollState{
		ownerID:          ownerID,
		userLabel:        userLabel,
		seenTrashed:      make(map[string]bool),
		seenRecent:       make(map[string]bool),
		lastNewAssetPoll: sweepStart.UTC(),
	}

	if trashPollInterval > 0 {
		trashClient := immich.NewClient(apiURL, key, false, false, dryRun, true, withDeleted, false, includeVideos, stackConcurrency, nil, "", "", logger)
		if trashClient != nil {
			if trashed, err := trashClient.FetchTrashedAssets(1000); err == nil {
				trashed = filterOutPartnerAssets(trashed, ownerID, logger)
				for _, a := range trashed {
					state.seenTrashed[a.ID] = true
				}
				logger.Debugf("Seeded fast trash poller for %s with %d existing trashed asset(s)", userLabel, len(state.seenTrashed))
			} else {
				logger.Warnf("Could not seed trashed assets for %s: %v", userLabel, err)
			}
		}
	}

	return state
}

/**************************************************************************************************
** restackRestoredAssets fetches active companion candidates for newly restored assets (using
** +/-25h capture windows when safe, or full fetch fallback otherwise), enriches stack metadata on
** matching pairs, runs StackBy + FilterRawJpgPairs, and creates/updates the stacks immediately.
**************************************************************************************************/
func restackRestoredAssets(key string, state *userPollState, restored []utils.TAsset, logger *logrus.Logger) {
	if len(restored) == 0 {
		return
	}

	stackClient := immich.NewClient(apiURL, key, false, replaceStacks, dryRun, withArchived, false, removeSingleAssetStacks, includeVideos, stackConcurrency, nil, "", "", logger)
	if stackClient == nil {
		logger.Errorf("Invalid stack client for API key: %s", maskAPIKey(key))
		return
	}

	var candidateAssets []utils.TAsset
	var err error
	usedWindowFetch := false

	windows, hasUnparseable := immich.BuildCaptureWindows(restored, captureWindowPadding)
	if stacker.UsesLocalDateTimeCriteria(criteria) && !hasUnparseable && len(windows) > 0 {
		candidateAssets, err = stackClient.FetchAssetsInWindows(1000, windows)
		if err != nil {
			logger.Errorf("Fast trash poll (%s): failed to fetch window assets for re-stacking: %v", state.userLabel, err)
			return
		}
		usedWindowFetch = true
	} else {
		logger.Debugf("Fast trash poll (%s): falling back to full asset fetch for re-stacking", state.userLabel)
		existingStacks, sErr := stackClient.FetchAllStacks()
		if sErr != nil {
			logger.Errorf("Fast trash poll (%s): failed to fetch stacks for re-stacking: %v", state.userLabel, sErr)
			return
		}
		candidateAssets, err = stackClient.FetchAssets(1000, existingStacks)
		if err != nil {
			logger.Errorf("Fast trash poll (%s): failed to fetch assets for re-stacking: %v", state.userLabel, err)
			return
		}
	}

	candidateAssets = filterOutPartnerAssets(candidateAssets, state.ownerID, logger)
	activeAssets := make([]utils.TAsset, 0, len(candidateAssets)+len(restored))
	for _, a := range candidateAssets {
		if !a.IsTrashed {
			activeAssets = append(activeAssets, a)
		}
	}
	// Merge restored assets (with IsTrashed=false) so re-stacking sees them even in dry-run mode
	// or before search indexing catches up.
	activeAssets = mergeAssetsByID(activeAssets, restored)

	stacks, err := stacker.StackBy(activeAssets, criteria, parentFilenamePromote, parentExtPromote, logger)
	if err != nil {
		logger.Errorf("Fast trash poll (%s): error stacking restored assets: %v", state.userLabel, err)
		return
	}

	restoredIDSet := make(map[string]bool, len(restored))
	for _, a := range restored {
		restoredIDSet[a.ID] = true
	}
	relevantStacks := filterStacksContainingAny(stacks, restoredIDSet)
	if len(relevantStacks) == 0 {
		logger.Debugf("Fast trash poll (%s): no matching companion found to re-stack for restored asset(s)", state.userLabel)
		return
	}

	if usedWindowFetch {
		toEnrichMap := make(map[string]utils.TAsset)
		for _, s := range relevantStacks {
			for _, a := range s {
				toEnrichMap[a.ID] = a
			}
		}
		toEnrich := make([]utils.TAsset, 0, len(toEnrichMap))
		for _, a := range toEnrichMap {
			toEnrich = append(toEnrich, a)
		}
		enriched := stackClient.EnrichAssetsWithStacks(toEnrich)
		for i := range relevantStacks {
			relevantStacks[i] = applyEnrichedStacks(relevantStacks[i], enriched)
		}
	}

	relevantStacks = stacker.FilterRawJpgPairs(relevantStacks)
	relevantStacks = filterStacksContainingAny(relevantStacks, restoredIDSet)
	if len(relevantStacks) > 0 {
		// Clean up any degenerate 1-asset remnant stack on a child asset so processStack never
		// skips re-stacking a restored pair when REPLACE_STACKS=false.
		for si := range relevantStacks {
			for ai := 1; ai < len(relevantStacks[si]); ai++ {
				st := relevantStacks[si][ai].Stack
				if st != nil && st.ID != "" && len(st.Assets) <= 1 {
					_, _ = stackClient.DeleteStack(st.ID, utils.REASON_DELETE_STACK_WITH_ONE_ASSET)
					relevantStacks[si][ai].Stack = nil
				}
			}
		}
		logger.Infof("🔗 Fast trash poll (%s): re-stacking %d restored pair(s)", state.userLabel, len(relevantStacks))
		processStacksConcurrently(stackClient, logger, relevantStacks)
	}
}

/**************************************************************************************************
** handleTrashRestores inspects IDs that disappeared from trash since the previous tick when
** --raw-jpg-pairs is enabled:
**   1. Calls GET /assets/{id} to distinguish active restores (!IsTrashed) from permanent deletes
**      (404 / 400 "Not found or no asset.read access", or still trashed).
**   2. Co-restores any paired opposite-category companion still sitting in trashedAssets via
**      POST /trash/restore/assets (respecting DRY_RUN).
**   3. Removes restored IDs from updatedSeen / newlyTrashed / trashedAssets and immediately
**      re-stacks all restored assets with their active companions.
**************************************************************************************************/
func handleTrashRestores(
	key string,
	trashClient *immich.Client,
	state *userPollState,
	disappearedIDs []string,
	trashedAssets []utils.TAsset,
	newlyTrashed []utils.TAsset,
	updatedSeen map[string]bool,
	logger *logrus.Logger,
) ([]utils.TAsset, []utils.TAsset) {
	userRestored := make([]utils.TAsset, 0, len(disappearedIDs))

	for _, id := range disappearedIDs {
		asset, err := trashClient.GetAssetOrNil(id)
		if err != nil {
			logger.Warnf("Fast trash poll (%s): failed to inspect disappeared trashed asset %s (will retry next tick): %v", state.userLabel, id, err)
			updatedSeen[id] = true
			continue
		}
		if asset == nil || asset.IsTrashed {
			logger.Debugf("Fast trash poll (%s): asset %s was permanently deleted (or still trashed)", state.userLabel, id)
			continue
		}
		if state.ownerID != "" && asset.OwnerID != "" && asset.OwnerID != state.ownerID {
			continue
		}
		if !stacker.IsCameraDevelopedFile(asset.OriginalFileName) && !stacker.IsRAWFile(asset.OriginalFileName) {
			logger.Debugf("Fast trash poll (%s): restored asset %s is not camera-developed or RAW, skipping", state.userLabel, asset.OriginalFileName)
			continue
		}
		userRestored = append(userRestored, *asset)
	}

	if len(userRestored) == 0 {
		return trashedAssets, newlyTrashed
	}

	logger.Infof("♻️  Fast trash poll (%s): detected %d restored asset(s)", state.userLabel, len(userRestored))
	allRestored := append([]utils.TAsset{}, userRestored...)

	if len(trashedAssets) > 0 {
		candidateTrashed := trashedAssets
		matchingTrashed := filterBasenameMatchingAssets(trashedAssets, userRestored)
		if len(matchingTrashed) > 0 {
			enriched := trashClient.EnrichAssetsWithStacks(append(append([]utils.TAsset{}, userRestored...), matchingTrashed...))
			userRestored = applyEnrichedStacks(userRestored, enriched)
			candidateTrashed = applyEnrichedStacks(trashedAssets, enriched)
		}

		companions, restoredBy, err := findCompanionsToRestore(
			userRestored, candidateTrashed, criteria, parentFilenamePromote, parentExtPromote, logger)
		if err != nil {
			logger.Errorf("Fast trash poll (%s): error finding companions to co-restore: %v", state.userLabel, err)
		} else if len(companions) > 0 {
			logRestoreSummary(logger, companions, restoredBy)

			companionIDs := make([]string, 0, len(companions))
			for cid := range companions {
				companionIDs = append(companionIDs, cid)
			}
			sort.Strings(companionIDs)

			if err := trashClient.RestoreAssets(companionIDs); err != nil {
				logger.Errorf("Fast trash poll (%s): error restoring companion assets: %v", state.userLabel, err)
			} else {
				trashedAssets = removeAssetsByIDMap(trashedAssets, companions)
				newlyTrashed = removeAssetsByIDMap(newlyTrashed, companions)
				for _, cid := range companionIDs {
					if !dryRun {
						delete(updatedSeen, cid)
					}
					comp := companions[cid]
					comp.IsTrashed = false
					comp.Stack = nil
					allRestored = append(allRestored, comp)
				}
			}
		}
	}

	restackRestoredAssets(key, state, allRestored, logger)
	return trashedAssets, newlyTrashed
}

/**************************************************************************************************
** pollTrashOnceForUser performs one lightweight incremental trash check:
**   1. Fetch trashed assets via server-side trashedAfter (1 tiny HTTP request).
**   2. When --raw-jpg-pairs is enabled, inspect any IDs that disappeared from trash since the
**      previous tick; co-restore paired companions and re-stack restored pairs immediately.
**   3. If no newly trashed triggers remain (or under --raw-jpg-pairs, all newly trashed assets are
**      non-developed files such as RAWs), record seenTrashed and return immediately without
**      fetching capture windows or enriching stacks.
**   4. Otherwise fetch active candidates in +/-25h capture windows around the trigger(s), enrich
**      matching-basename stack info, and cascade trash.
**************************************************************************************************/
func pollTrashOnceForUser(key string, state *userPollState, logger *logrus.Logger) {
	client := immich.NewClient(apiURL, key, false, false, dryRun, true, withDeleted, false, includeVideos, stackConcurrency, nil, "", "", logger)
	if client == nil {
		logger.Errorf("Invalid client for API key: %s", maskAPIKey(key))
		return
	}

	trashedAssets, err := client.FetchTrashedAssets(1000)
	if err != nil {
		logger.Errorf("Fast trash poll failed for %s: %v", state.userLabel, err)
		return
	}
	trashedAssets = filterOutPartnerAssets(trashedAssets, state.ownerID, logger)

	newTrashed, disappearedIDs, updatedSeen := diffTrashChanges(trashedAssets, state.seenTrashed)

	if rawJpgPairs && len(disappearedIDs) > 0 {
		trashedAssets, newTrashed = handleTrashRestores(key, client, state, disappearedIDs, trashedAssets, newTrashed, updatedSeen, logger)
	}

	if len(newTrashed) == 0 {
		state.seenTrashed = updatedSeen
		logger.Debugf("Fast trash poll (%s): no newly trashed assets (%d total in trash)", state.userLabel, len(trashedAssets))
		return
	}

	cascadeTriggers := newTrashed
	if rawJpgPairs {
		cascadeTriggers = filterCameraDevelopedAssets(newTrashed)
		if len(cascadeTriggers) == 0 {
			state.seenTrashed = updatedSeen
			logger.Debugf("Fast trash poll (%s): %d newly trashed non-developed asset(s); skipping window fetch under one-way cascade", state.userLabel, len(newTrashed))
			return
		}
	}

	logger.Infof("🗑️  Fast trash poll (%s): detected %d newly trashed trigger asset(s)", state.userLabel, len(cascadeTriggers))

	var candidateAssets []utils.TAsset
	windows, hasUnparseable := immich.BuildCaptureWindows(cascadeTriggers, captureWindowPadding)
	if stacker.UsesLocalDateTimeCriteria(criteria) && !hasUnparseable && len(windows) > 0 {
		candidateAssets, err = client.FetchAssetsInWindows(1000, windows)
		if err != nil {
			logger.Errorf("Fast trash poll (%s): failed to fetch window candidates: %v", state.userLabel, err)
			return
		}
	} else {
		logger.Debugf("Fast trash poll (%s): falling back to full asset fetch (criteria without localDateTime or missing capture time)", state.userLabel)
		existingStacks, sErr := client.FetchAllStacks()
		if sErr != nil {
			logger.Errorf("Fast trash poll (%s): failed to fetch stacks: %v", state.userLabel, sErr)
			return
		}
		candidateAssets, err = client.FetchAssets(1000, existingStacks)
		if err != nil {
			logger.Errorf("Fast trash poll (%s): failed to fetch all assets: %v", state.userLabel, err)
			return
		}
		for i := range cascadeTriggers {
			if st, ok := existingStacks[cascadeTriggers[i].ID]; ok {
				stCopy := st
				cascadeTriggers[i].Stack = &stCopy
			}
		}
	}

	candidateAssets = filterOutPartnerAssets(candidateAssets, state.ownerID, logger)
	activeAssets := make([]utils.TAsset, 0, len(candidateAssets))
	for _, a := range candidateAssets {
		if !a.IsTrashed {
			activeAssets = append(activeAssets, a)
		}
	}

	// For --raw-jpg-pairs, enrich existing Stack.IDs on both the triggers and the handful of
	// active assets sharing a basename with them so existing stack partners are preserved.
	if rawJpgPairs {
		matching := filterBasenameMatchingAssets(activeAssets, cascadeTriggers)
		if len(matching) > 0 {
			enriched := client.EnrichAssetsWithStacks(append(append([]utils.TAsset{}, cascadeTriggers...), matching...))
			cascadeTriggers = applyEnrichedStacks(cascadeTriggers, enriched)
			activeAssets = applyEnrichedStacks(activeAssets, enriched)
		}
	}

	assetsToTrash, triggeredBy, replacedCount, err := findStackRelatedAssets(
		cascadeTriggers, activeAssets, criteria, parentFilenamePromote, parentExtPromote, rawJpgPairs, logger)
	if err != nil {
		logger.Errorf("Fast trash poll (%s): error analyzing candidates: %v", state.userLabel, err)
		return
	}
	if replacedCount > 0 {
		logger.Infof("🔄 Fast trash poll (%s): skipped %d trashed asset(s) with an active copy", state.userLabel, replacedCount)
	}

	if len(assetsToTrash) == 0 {
		logger.Debugf("Fast trash poll (%s): no companion assets to trash", state.userLabel)
		state.seenTrashed = updatedSeen
		return
	}

	logTrashSummary(logger, assetsToTrash, triggeredBy)

	assetIDs := make([]string, 0, len(assetsToTrash))
	for id := range assetsToTrash {
		assetIDs = append(assetIDs, id)
	}
	sort.Strings(assetIDs)
	if err := client.TrashAssets(assetIDs); err != nil {
		logger.Errorf("Fast trash poll (%s): error moving assets to trash: %v", state.userLabel, err)
		return
	}

	if !dryRun {
		for _, id := range assetIDs {
			updatedSeen[id] = true
		}
	}
	state.seenTrashed = updatedSeen
}

/**************************************************************************************************
** pollNewAssetsOnceForUser performs one lightweight incremental check for newly uploaded assets:
**   1. Query POST /search/metadata with createdAfter (1 tiny HTTP request when idle).
**   2. If no unseen asset IDs arrived, return immediately.
**   3. Otherwise fetch +/-25h capture windows around the new assets, compute candidate stacks
**      touching them, enrich only those candidate assets' existing stacks, and apply updates.
**************************************************************************************************/
func pollNewAssetsOnceForUser(key string, state *userPollState, logger *logrus.Logger) {
	client := immich.NewClient(apiURL, key, false, replaceStacks, dryRun, withArchived, withDeleted, removeSingleAssetStacks, includeVideos, stackConcurrency, filterAlbumIDs, filterTakenAfter, filterTakenBefore, logger)
	if client == nil {
		logger.Errorf("Invalid client for API key: %s", maskAPIKey(key))
		return
	}

	pollStart := time.Now().UTC()
	since := state.lastNewAssetPoll.Add(-recentAssetOverlap)

	recentAssets, err := client.FetchRecentAssets(1000, since)
	if err != nil {
		logger.Errorf("Fast new-assets poll failed for %s: %v", state.userLabel, err)
		return
	}
	recentAssets = filterOutPartnerAssets(recentAssets, state.ownerID, logger)

	newAssets, updatedSeen := diffNewAssets(recentAssets, state.seenRecent)
	if len(newAssets) == 0 {
		state.seenRecent = updatedSeen
		state.lastNewAssetPoll = pollStart
		logger.Debugf("Fast new-assets poll (%s): no newly uploaded assets", state.userLabel)
		return
	}

	logger.Infof("🆕 Fast new-assets poll (%s): detected %d newly uploaded asset(s)", state.userLabel, len(newAssets))

	windows, hasUnparseable := immich.BuildCaptureWindows(newAssets, captureWindowPadding)
	if !stacker.UsesLocalDateTimeCriteria(criteria) || hasUnparseable || len(windows) == 0 {
		logger.Debugf("Fast new-assets poll (%s): falling back to full stacker run", state.userLabel)
		runStackerOnce(client, logger, state.ownerID)
		state.seenRecent = updatedSeen
		state.lastNewAssetPoll = pollStart
		return
	}

	windowAssets, err := client.FetchAssetsInWindows(1000, windows)
	if err != nil {
		logger.Errorf("Fast new-assets poll (%s): failed to fetch window assets: %v", state.userLabel, err)
		return
	}
	windowAssets = filterOutPartnerAssets(windowAssets, state.ownerID, logger)
	windowAssets = mergeAssetsByID(windowAssets, newAssets)

	stacks, err := stacker.StackBy(windowAssets, criteria, parentFilenamePromote, parentExtPromote, logger)
	if err != nil {
		logger.Errorf("Fast new-assets poll (%s): error stacking window assets: %v", state.userLabel, err)
		return
	}

	newIDSet := make(map[string]bool, len(newAssets))
	for _, a := range newAssets {
		newIDSet[a.ID] = true
	}
	relevantStacks := filterStacksContainingAny(stacks, newIDSet)
	if len(relevantStacks) == 0 {
		logger.Debugf("Fast new-assets poll (%s): no candidate stacks for newly uploaded assets", state.userLabel)
		state.seenRecent = updatedSeen
		state.lastNewAssetPoll = pollStart
		return
	}

	// Enrich only the assets inside relevantStacks with existing Immich stack info so
	// processStack and FilterRawJpgPairs know the current stack state without calling GET /stacks.
	toEnrichMap := make(map[string]utils.TAsset)
	for _, s := range relevantStacks {
		for _, a := range s {
			toEnrichMap[a.ID] = a
		}
	}
	toEnrich := make([]utils.TAsset, 0, len(toEnrichMap))
	for _, a := range toEnrichMap {
		toEnrich = append(toEnrich, a)
	}
	enriched := client.EnrichAssetsWithStacks(toEnrich)
	for i := range relevantStacks {
		relevantStacks[i] = applyEnrichedStacks(relevantStacks[i], enriched)
	}

	if rawJpgPairs {
		relevantStacks = stacker.FilterRawJpgPairs(relevantStacks)
		relevantStacks = filterStacksContainingAny(relevantStacks, newIDSet)
	}

	if len(relevantStacks) > 0 {
		processStacksConcurrently(client, logger, relevantStacks)
	}

	state.seenRecent = updatedSeen
	state.lastNewAssetPoll = pollStart
}

/**************************************************************************************************
** runFastPollingCronLoop runs full sweeps every cronInterval seconds while interleaving
** lightweight trash checks (trashPollInterval) and/or new-asset checks (newAssetsPollInterval)
** sequentially in one scheduler loop.
**************************************************************************************************/
func runFastPollingCronLoop(apiKeys []string, apiURL string, logger *logrus.Logger) {
	logger.Infof("Fast polling enabled: full sweep=%ds, trash poll=%ds, new-assets poll=%ds",
		cronInterval, trashPollInterval, newAssetsPollInterval)

	states := make(map[string]*userPollState, len(apiKeys))

	runFullSweep := func() {
		sweepStart := time.Now().UTC()
		for i, key := range apiKeys {
			if i > 0 {
				logger.Infof("\n")
			}
			client := immich.NewClient(apiURL, key, resetStacks, replaceStacks, dryRun, withArchived, withDeleted, removeSingleAssetStacks, includeVideos, stackConcurrency, filterAlbumIDs, filterTakenAfter, filterTakenBefore, logger)
			if client == nil {
				logger.Errorf("Invalid client for API key: %s", maskAPIKey(key))
				continue
			}
			user, err := client.GetCurrentUser()
			if err != nil {
				logger.Errorf("Failed to fetch user for API key: %s: %v", maskAPIKey(key), err)
				continue
			}
			userLabel := user.Name + " (" + user.Email + ")"
			logger.Infof("=====================================================================================")
			logger.Infof("Running full sweep for user: %s", userLabel)
			logger.Infof("=====================================================================================")
			runStackerOnce(client, logger, user.ID)
			if fixTrashAfterStacking {
				logger.Infof("\n")
				fixTrashForAPIKey(key, logger)
			}
			states[key] = seedUserPollState(key, user.ID, userLabel, sweepStart, logger)
		}
	}

	// Initial full sweep & state seeding on startup.
	runFullSweep()

	now := time.Now()
	nextFullSweep := now.Add(time.Duration(cronInterval) * time.Second)
	var nextTrashPoll, nextNewAssetsPoll time.Time
	if trashPollInterval > 0 {
		nextTrashPoll = now.Add(time.Duration(trashPollInterval) * time.Second)
	}
	if newAssetsPollInterval > 0 {
		nextNewAssetsPoll = now.Add(time.Duration(newAssetsPollInterval) * time.Second)
	}

	for {
		wakeAt := nextScheduleWake(nextFullSweep, nextTrashPoll, nextNewAssetsPoll)
		if sleepDur := time.Until(wakeAt); sleepDur > 0 {
			time.Sleep(sleepDur)
		}

		now = time.Now()
		if !now.Before(nextFullSweep) {
			runFullSweep()
			now = time.Now()
			nextFullSweep = now.Add(time.Duration(cronInterval) * time.Second)
			if trashPollInterval > 0 {
				nextTrashPoll = now.Add(time.Duration(trashPollInterval) * time.Second)
			}
			if newAssetsPollInterval > 0 {
				nextNewAssetsPoll = now.Add(time.Duration(newAssetsPollInterval) * time.Second)
			}
			continue
		}

		if newAssetsPollInterval > 0 && !now.Before(nextNewAssetsPoll) {
			for _, key := range apiKeys {
				if st, ok := states[key]; ok {
					pollNewAssetsOnceForUser(key, st, logger)
				}
			}
			nextNewAssetsPoll = time.Now().Add(time.Duration(newAssetsPollInterval) * time.Second)
		}

		if trashPollInterval > 0 && !now.Before(nextTrashPoll) {
			for _, key := range apiKeys {
				if st, ok := states[key]; ok {
					pollTrashOnceForUser(key, st, logger)
				}
			}
			nextTrashPoll = time.Now().Add(time.Duration(trashPollInterval) * time.Second)
		}
	}
}
