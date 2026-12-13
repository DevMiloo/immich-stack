/**************************************************************************************************
** Lightweight incremental polling loop for large libraries (e.g. 100k+ assets).
** Runs fast, targeted trash checks (TRASH_POLL_INTERVAL) and fast new-upload stacking checks
** (NEW_ASSETS_POLL_INTERVAL) between periodic full-library sweeps (CRON_INTERVAL).
**************************************************************************************************/

package main

import (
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
** bounded and restored-then-redeleted assets trigger again).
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
** filterStacksContainingAny returns only stacks that include at least one asset whose ID is in
** targetIDs. Used during fast new-upload polling so we only enrich and process stacks touched
** by newly uploaded files.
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
** pollTrashOnceForUser performs one lightweight incremental trash check:
**   1. Fetch trashed assets via server-side trashedAfter (1 tiny HTTP request).
**   2. If no new trashed IDs appeared since the last poll, return immediately.
**   3. Otherwise fetch only active candidates in +/-25h capture windows around the new trashed
**      asset(s) (falling back to full fetch only when criteria do not constrain LocalDateTime or
**      capture time is missing), enrich matching-basename stack info, and cascade trash.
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

	newTrashed, updatedSeen := diffNewAssets(trashedAssets, state.seenTrashed)
	if len(newTrashed) == 0 {
		state.seenTrashed = updatedSeen
		logger.Debugf("Fast trash poll (%s): no newly trashed assets (%d total in trash)", state.userLabel, len(trashedAssets))
		return
	}

	logger.Infof("🗑️  Fast trash poll (%s): detected %d newly trashed asset(s)", state.userLabel, len(newTrashed))

	var candidateAssets []utils.TAsset
	windows, hasUnparseable := immich.BuildCaptureWindows(newTrashed, captureWindowPadding)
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
	}

	candidateAssets = filterOutPartnerAssets(candidateAssets, state.ownerID, logger)
	activeAssets := make([]utils.TAsset, 0, len(candidateAssets))
	for _, a := range candidateAssets {
		if !a.IsTrashed {
			activeAssets = append(activeAssets, a)
		}
	}

	// For --raw-jpg-pairs, enrich existing Stack.IDs only on the handful of active assets sharing
	// a basename with the newly trashed asset(s) so existing stack partners are preserved.
	if rawJpgPairs {
		matching := filterBasenameMatchingAssets(activeAssets, newTrashed)
		if len(matching) > 0 {
			enriched := client.EnrichAssetsWithStacks(matching)
			activeAssets = applyEnrichedStacks(activeAssets, enriched)
		}
	}

	assetsToTrash, triggeredBy, replacedCount, err := findStackRelatedAssets(
		newTrashed, activeAssets, criteria, parentFilenamePromote, parentExtPromote, rawJpgPairs, logger)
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
	if err := client.TrashAssets(assetIDs); err != nil {
		logger.Errorf("Fast trash poll (%s): error moving assets to trash: %v", state.userLabel, err)
		return
	}

	for _, id := range assetIDs {
		updatedSeen[id] = true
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
