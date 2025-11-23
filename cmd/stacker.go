/**************************************************************************************************
** Stacker command implementation for the Immich CLI application.
** Handles the main stacking operations, including asset grouping and stack management.
**************************************************************************************************/

package main

import (
	"strings"
	"time"

	"github.com/majorfi/immich-stack/pkg/immich"
	"github.com/majorfi/immich-stack/pkg/stacker"
	"github.com/majorfi/immich-stack/pkg/utils"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

/**************************************************************************************************
** Extracts parent and child asset IDs from a stack of assets. The first asset is considered
** the parent, while subsequent assets are treated as children. This function is used when
** creating new stacks or modifying existing ones.
**
** @param stack - Array of assets to process
** @return parentID - ID of the parent asset
** @return childrenIDs - Array of child asset IDs
** @return newStackIDs - Combined array of parent and child IDs
**************************************************************************************************/
func getParentAndChildrenIDs(stack []utils.TAsset) (string, []string, []string) {
	parentID := stack[0].ID
	childrenIDs := make([]string, 0, len(stack)-1)
	for _, asset := range stack[1:] {
		if asset.ID != parentID {
			childrenIDs = append(childrenIDs, asset.ID)
		}
	}
	newStackIDs := append([]string{parentID}, utils.RemoveEmptyStrings(childrenIDs)...)
	return parentID, childrenIDs, newStackIDs
}

/**************************************************************************************************
** Retrieves the original stack configuration from Immich for a given stack of assets.
** This is used to compare existing stacks with proposed new configurations.
**
** @param stack - Array of assets to process
** @return parentID - ID of the parent asset in existing stack
** @return childrenIDs - Array of child asset IDs in existing stack
** @return originalStackIDs - Combined array of existing parent and child IDs
**************************************************************************************************/
func getOriginalStackIDs(stack []utils.TAsset) (string, []string, []string) {
	if len(stack) == 0 {
		return "", nil, nil
	}

	var existingStack *utils.TStack
	for _, asset := range stack {
		if asset.Stack != nil {
			existingStack = asset.Stack
			break
		}
	}

	if existingStack == nil {
		return "", nil, nil
	}

	parentID := existingStack.PrimaryAssetID

	if len(existingStack.Assets) == 0 {
		return parentID, nil, []string{parentID}
	}

	childrenIDs := make([]string, 0, len(existingStack.Assets)-1)
	for _, asset := range existingStack.Assets {
		if asset.ID != parentID {
			childrenIDs = append(childrenIDs, asset.ID)
		}
	}

	originalStackIDs := append([]string{parentID}, childrenIDs...)
	return parentID, childrenIDs, originalStackIDs
}

/**************************************************************************************************
** Validates if a proposed stack configuration is valid. A valid stack must have at least
** one child asset and the parent asset must not be listed as a child.
**
** @param newStackIDs - Array of asset IDs to validate
** @return bool - True if the stack configuration is valid
**************************************************************************************************/
func isValidStack(newStackIDs []string) bool {
	newStackIDs = utils.RemoveEmptyStrings(newStackIDs)
	if len(newStackIDs) <= 1 {
		return false
	}
	parentID := newStackIDs[0]
	for _, childID := range newStackIDs[1:] {
		if childID == parentID {
			return false
		}
	}
	return true
}

/**************************************************************************************************
** Determines if a stack needs to be updated by comparing original and expected configurations.**
** Takes into account the replaceStacks flag to decide whether to force updates.
**
** @param originalStack - Array of IDs from existing stack
** @param expectedStack - Array of IDs from proposed new stack
** @return bool - True if the stack needs to be updated
**************************************************************************************************/
func needsStackUpdate(originalStack, expectedStack []string) bool {
	if len(expectedStack) <= 1 {
		return false
	}
	if len(originalStack) != len(expectedStack) {
		return true
	}

	if !utils.AreArraysEqual(originalStack, expectedStack) && replaceStacks {
		return true
	}
	return false
}

/**************************************************************************************************
** Identifies any child assets that are already part of existing stacks. This is used to
** prevent conflicts when creating new stacks and to handle stack replacement scenarios.
**
** @param stack - Array of assets to check
** @return []string - Array of stack IDs where conflicts were found
** @return bool - True if any conflicts were found
**************************************************************************************************/
func getChildrenWithStack(stack []utils.TAsset) ([]string, bool) {
	childrenWithStack := make([]string, 0)
	for _, asset := range stack[1:] {
		if asset.Stack != nil {
			childrenWithStack = append(childrenWithStack, asset.Stack.ID)
		}
	}
	return childrenWithStack, len(childrenWithStack) > 0
}

/**************************************************************************************************
** Main execution logic for the stacker process. Handles the core workflow of fetching assets,
** grouping them into stacks, and applying updates to Immich. Includes detailed logging and
** error handling throughout the process.
**
** @param cmd - Cobra command instance
** @param args - Command line arguments
**************************************************************************************************/
func runStacker(cmd *cobra.Command, args []string) {
	logger := loadEnv()

	/**********************************************************************************************
	** Support multiple API keys (comma-separated).
	**********************************************************************************************/
	apiKeys := utils.RemoveEmptyStrings(func(keys []string) []string {
		for i, key := range keys {
			keys[i] = strings.TrimSpace(key)
		}
		return keys
	}(strings.Split(apiKey, ",")))
	if len(apiKeys) == 0 {
		logger.Fatalf("No API key(s) provided.")
	}

	if runMode == "cron" {
		logger.Infof("Running in cron mode with interval of %d seconds", cronInterval)
		runCronLoopForAllUsers(apiKeys, apiURL, logger)
	} else {
		for i, key := range apiKeys {
			if i > 0 {
				logger.Infof("\n")
			}
			client := immich.NewClient(apiURL, key, resetStacks, replaceStacks, dryRun, withArchived, withDeleted, removeSingleAssetStacks, logger)
			if client == nil {
				logger.Errorf("Invalid client for API key: %s", key)
				continue
			}
			user, err := client.GetCurrentUser()
			if err != nil {
				logger.Errorf("Failed to fetch user for API key: %s: %v", key, err)
				continue
			}
			logger.Infof("=====================================================================================")
			logger.Infof("Running for user: %s (%s)", user.Name, user.Email)
			logger.Infof("=====================================================================================")
			logger.Info("Running in once mode")
			runStackerOnce(client, logger)
		}
	}
}

// - Stack only: basename + .jpg with basename + RAW (one of each per stack)
// - Never stack: basename + .jpg with basename + .jpg (true duplicates)
//                basename + .nef with basename + .dng (RAW+RAW)
// - If there are duplicates (e.g. 2 JPGs, 2 RAWs), create separate stacks for each.
// - When seperate stacks are created from duplicates, group the ones that are in the same directory.
func filterStacks(stacks [][]utils.TAsset) [][]utils.TAsset {
    filtered := make([][]utils.TAsset, 0, len(stacks))
    for _, stack := range stacks {
        // Group assets by extension
        byExt := map[string][]utils.TAsset{}
        basenames := map[string]bool{}
        dirs := map[string]bool{}
        for _, asset := range stack {
            parts := strings.Split(asset.OriginalFileName, ".")
            if len(parts) < 2 {
                continue
            }
            ext := strings.ToLower(parts[len(parts)-1])
            byExt[ext] = append(byExt[ext], asset)
            basename := strings.Join(parts[:len(parts)-1], ".")
            basenames[basename] = true

            // Get directory
            dir := ""
            if idx := strings.LastIndex(asset.OriginalFileName, "/"); idx != -1 {
                dir = asset.OriginalFileName[:idx]
            }
            dirs[dir] = true
        }
        // Only stack if all assets have the same basename
        if len(basenames) != 1 {
            filtered = append(filtered, stack)
            continue
        }
        // Only stack if all assets are in the same directory
        if len(dirs) != 1 {
            filtered = append(filtered, stack)
            continue
        }
        // If more than one JPG or more than one RAW, split into separate stacks
        jpgs := byExt["jpg"]
        nefs := byExt["nef"]
        dngs := byExt["dng"]
        rafs := byExt["raf"]

        // If only one JPG and one RAW, stack as usual
        if len(jpgs) == 1 && (len(nefs)+len(dngs)+len(rafs) == 1) {
            filtered = append(filtered, stack)
            continue
        }
        // If only one JPG and no RAW, or only one RAW and no JPG, treat as single asset stack
        if len(jpgs)+len(nefs)+len(dngs)+len(rafs) == 1 {
            filtered = append(filtered, stack)
            continue
        }
        // If multiple JPGs or multiple RAWs, split
        max := maxInt(len(jpgs), len(nefs), len(dngs), len(rafs))
        for i := 0; i < max; i++ {
            newStack := []utils.TAsset{}
            if i < len(jpgs) {
                newStack = append(newStack, jpgs[i])
            }
            if i < len(nefs) {
                newStack = append(newStack, nefs[i])
            } else if i < len(dngs) {
                newStack = append(newStack, dngs[i])
            } else if i < len(rafs) {
                newStack = append(newStack, rafs[i])
            }
            // Only stack if more than one asset in the stack
            if len(newStack) > 1 {
                filtered = append(filtered, newStack)
            } else if len(newStack) == 1 {
                // Optionally, add single assets as their own stack
                filtered = append(filtered, newStack)
            }
        }
    }
    return filtered
}

//get max of ints
func maxInt(nums ...int) int {
    max := 0
    for _, n := range nums {
        if n > max {
            max = n
        }
    }
    return max
}


/**************************************************************************************************
** Runs the stacker process once, handling all the core functionality of fetching assets,
** grouping them into stacks, and applying updates to Immich.
**
** @param client - Immich client instance
** @param logger - Logger instance for outputting status and errors
**************************************************************************************************/
func runStackerOnce(client *immich.Client, logger *logrus.Logger) {
	/**********************************************************************************************
	** Fetch all the assets from Immich.
	**********************************************************************************************/
	existingStacks, err := client.FetchAllStacks()
	if err != nil {
		logger.Fatalf("Error fetching stacks: %v", err)
	}
	assets, err := client.FetchAssets(1000, existingStacks)
	if err != nil {
		logger.Fatalf("Error fetching assets: %v", err)
	}

	/**********************************************************************************************
	** Group the assets into stacks.
	**********************************************************************************************/
	stacks, err := stacker.StackBy(assets, criteria, parentFilenamePromote, parentExtPromote, logger)
	if err != nil {
		logger.Fatalf("Error stacking assets: %v", err)
	}

	stacks = filterStacks(stacks) // <-- Add this line

	for i, stack := range stacks {
		_, _, newStackIDs := getParentAndChildrenIDs(stack)
		_, _, originalStackIDs := getOriginalStackIDs(stack)

		/******************************************************************************************
		** Adding debug logs
		******************************************************************************************/
		{
			logger.Debugf("--------------------------------")
			logger.Debugf("%d/%d Key: %s", i+1, len(stacks), stack[0].OriginalFileName)
			logger.WithFields(logrus.Fields{
				"Name": stack[0].OriginalFileName,
				"ID":   stack[0].ID,
				"Time": stack[0].LocalDateTime,
			}).Debugf("\tParent")
			for _, child := range stack[1:] {
				logger.WithFields(logrus.Fields{
					"Name": child.OriginalFileName,
					"ID":   child.ID,
					"Time": child.LocalDateTime,
				}).Debugf("\tChild")
			}
		}

		/******************************************************************************************
		** Doing standard stacker checks.
		******************************************************************************************/
		if !isValidStack(newStackIDs) {
			logger.Debugf("\t⚠️ Invalid stack: %s", stack[0].OriginalFileName)
			continue
		}
		if !needsStackUpdate(originalStackIDs, newStackIDs) {
			logger.Debugf("\tℹ️ No update needed for stack: %s", stack[0].OriginalFileName)
			continue
		}
		childrenWithStack, hasChildrenWithStack := getChildrenWithStack(stack)
		if hasChildrenWithStack && !replaceStacks {
			logger.Debugf("\tℹ️ No replaceStacks, skipping stack: %s", stack[0].OriginalFileName)
			continue
		}

		/******************************************************************************************
		** Adding info logs, but only if we are not in debug mode.
		******************************************************************************************/
		{
			if !logger.IsLevelEnabled(logrus.DebugLevel) {
				logger.Infof("--------------------------------")
				logger.Infof("%d/%d Key: %s", i+1, len(stacks), stack[0].OriginalFileName)
			}
			if !logger.IsLevelEnabled(logrus.DebugLevel) {
				logger.WithFields(logrus.Fields{
					"Name": stack[0].OriginalFileName,
					"ID":   stack[0].ID,
					"Time": stack[0].LocalDateTime,
				}).Infof("\tParent")
				for _, child := range stack[1:] {
					logger.WithFields(logrus.Fields{
						"Name": child.OriginalFileName,
						"ID":   child.ID,
						"Time": child.LocalDateTime,
					}).Infof("\tChild")
				}
			}
		}

		/******************************************************************************************
		** Add comparison debug logging.
		******************************************************************************************/
		if logger.IsLevelEnabled(logrus.DebugLevel) {
			logger.Debugf("\tStack comparison:")
			logger.Debugf("\t  Original: %v", originalStackIDs)
			logger.Debugf("\t  Expected: %v", newStackIDs)
			logger.Debugf("\t  REPLACE_STACKS: %v", replaceStacks)
		}

		/******************************************************************************************
		** Delete children stacks if replaceStacks is true.
		******************************************************************************************/
		if replaceStacks {
			for _, childID := range childrenWithStack {
				client.DeleteStack(childID, utils.REASON_REPLACE_CHILD_STACK_WITH_NEW_ONE)
			}
		}

		/******************************************************************************************
		** Determine action type for logging.
		******************************************************************************************/
		var actionMsg string
		if len(originalStackIDs) == 0 {
			actionMsg = "\t🆕 Creating new stack"
		} else if replaceStacks && len(childrenWithStack) > 0 {
			actionMsg = "\t🔄 Replacing existing stack (deleted child stacks)"
		} else {
			actionMsg = "\t✏️  Updating stack configuration"
		}
		logger.Info(actionMsg)

		/******************************************************************************************
		** Modify the stack after a little delay to avoid self-rekt.
		******************************************************************************************/
		time.Sleep(100 * time.Millisecond)
		if err := client.ModifyStack(newStackIDs); err != nil {
			logger.Errorf("Error modifying stack: %v", err)
		}
	}
}

/**************************************************************************************************
** Runs the stacker process in a continuous loop for all users. Processes each user sequentially
** in each iteration to ensure all users are handled.
**
** @param apiKeys - Array of API keys for each user
** @param apiURL - Base URL for the Immich API
** @param logger - Logger instance for outputting status and errors
**************************************************************************************************/
func runCronLoopForAllUsers(apiKeys []string, apiURL string, logger *logrus.Logger) {
	for {
		for i, key := range apiKeys {
			if i > 0 {
				logger.Infof("\n")
			}
			client := immich.NewClient(apiURL, key, resetStacks, replaceStacks, dryRun, withArchived, withDeleted, removeSingleAssetStacks, logger)
			if client == nil {
				logger.Errorf("Invalid client for API key: %s", key)
				continue
			}
			user, err := client.GetCurrentUser()
			if err != nil {
				logger.Errorf("Failed to fetch user for API key: %s: %v", key, err)
				continue
			}
			logger.Infof("=====================================================================================")
			logger.Infof("Running for user: %s (%s)", user.Name, user.Email)
			logger.Infof("=====================================================================================")
			runStackerOnce(client, logger)
		}
		logger.Infof("Sleeping for %d seconds until next run", cronInterval)
		time.Sleep(time.Duration(cronInterval) * time.Second)
	}
}
