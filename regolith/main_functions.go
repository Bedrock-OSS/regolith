package regolith

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Bedrock-OSS/go-burrito/burrito"
)

var disallowedFiles = []string{
	"config.json",
	"packs",
	".regolith",
	".gitignore",
}

// Install handles the "regolith install" command. It installs specific filters
// from the internet and adds them to the filtersDefinitions list in the
// config.json file.
//
// The "filters" parameter is a list of filters to install in the format
// <filter-url>==<filter-version> or <filter-url>.
// "filter-url" is the URL of the filter to install.
// "filter-version" is the version of the filter. It can be semver, git commit
// hash, "HEAD", or "latest". "HEAD" means that the filter will be
// updated to the latest SHA commit and "latest" updates the filter to the latest
// version tag. If "filter-version" is not specified, the filter will be
// installed with the latest version or HEAD if there is no valid version tags.
//
// A filter from an npm registry is given as npm:<package>==<version> or
// npm:<package> (npm:<package>@<version> works too). Its version is an exact
// version, a semver range or a dist-tag; "HEAD" isn't valid for it. Without a
// version, the exact version that "latest" resolves to is written to the
// config. The filter is added under the package name without its scope.
//
// The "force" parameter is a boolean that determines if the installation
// should be forced even if the filter is already installed.
//
// The "debug" parameter is a boolean that determines if the debug messages
// should be printed.
func Install(filters []string, force, refreshResolvers, refreshFilters bool, profiles []string, debug bool, env string) error {
	InitLogging(debug)
	defer ShutdownLogging()
	if err := loadEnvFileFromArg(env); err != nil {
		return burrito.WrapErrorf(err, loadEnvFileFromArgError, env)
	}
	Logger.Info("Installing filters...")
	// Git is only needed for the filters hosted in Git repositories
	if !hasGit() {
		for _, filter := range filters {
			if !strings.HasPrefix(filter, "npm:") {
				Logger.Warn(gitNotInstalledWarning)
				break
			}
		}
	}
	config, err := LoadConfigAsMap()
	if err != nil {
		return burrito.WrapError(err, "Unable to load config file.")
	}
	// Check if selected profiles exist
	for _, profile := range profiles {
		_, err := FindByJSONPath[map[string]any](config, "regolith/profiles/"+EscapePathPart(profile))
		if err != nil {
			return burrito.WrapErrorf(
				err, "Profile %s does not exist or is invalid.", profile)
		}
	}
	// Get parts of config file required for installation
	dataPath, err := dataPathFromConfigMap(config)
	if err != nil {
		return burrito.WrapError(err, "Failed to get data path from config file.")
	}
	filterDefinitions, err := filterDefinitionsFromConfigMap(config)
	if err != nil {
		return burrito.WrapError(
			err,
			"Failed to get the list of filter definitions from config file.")
	}
	// Get dotRegolithPath
	dotRegolithPath, err := GetDotRegolith(".")
	if err != nil {
		return burrito.WrapError(
			err, "Unable to get the path to regolith cache folder.")
	}
	// Lock the session
	unlockSession, sessionLockErr := acquireSessionLock(dotRegolithPath)
	if sessionLockErr != nil {
		return burrito.WrapError(sessionLockErr, acquireSessionLockError)
	}
	defer func() { sessionLockErr = unlockSession() }()
	// Parse arguments into download tasks (requires downloading resolvers)
	parsedArgs, err := parseInstallFilterArgs(filters, refreshResolvers)
	if err != nil {
		return burrito.WrapError(err, "Failed to parse arguments.")
	}
	// Check if the filters are already installed if force mode is disabled
	if !force {
		for _, parsedArg := range parsedArgs {
			_, ok := filterDefinitions[parsedArg.name]
			if ok {
				return burrito.WrappedErrorf(
					"The filter is already on the filter definitions list.\n"+
						"Filter: %s\n"+
						"If you want to force the installation of the filter, "+
						"please add \"--update\" flag to your "+
						"\"regolith install\" command", parsedArg.name)
			}
		}
	}
	// Convert to filter definitions for download
	filterInstallers := make(map[string]FilterInstaller, 0)
	for _, parsedArg := range parsedArgs {
		if parsedArg.npmPackage != "" {
			// Get the filter definition from the npm registry
			npmFilterDefinition, err := NpmFilterDefinitionFromTheRegistry(
				parsedArg.npmPackage, parsedArg.name, parsedArg.version)
			if err != nil {
				return burrito.PassError(err)
			}
			filterInstallers[parsedArg.name] = npmFilterDefinition
			continue
		}
		// Get the filter definition from the Internet
		remoteFilterDefinition, err := FilterDefinitionFromTheInternet(
			parsedArg.url, parsedArg.name, parsedArg.version)
		if err != nil {
			return burrito.PassError(err)
		}
		if parsedArg.version == "HEAD" || parsedArg.version == "latest" {
			// The "HEAD" and "latest" keywords should be the same in the
			// config file don't lock them to the actual versions
			remoteFilterDefinition.Version = parsedArg.version
		}
		filterInstallers[parsedArg.name] = remoteFilterDefinition
	}
	// Download the filter definitions
	err = installFilters(
		filterInstallers, force, dataPath, dotRegolithPath, refreshFilters)
	if err != nil {
		return burrito.WrapError(err, "Failed to install filters.")
	}

	err = addFiltersToConfig(config, filterInstallers, profiles)
	if err != nil {
		return burrito.WrapErrorf(
			err,
			"Successfully downloaded %v filters"+
				"but failed to update the config file.\n"+
				"Run \"regolith clean\" to fix invalid cache state.",
			len(filterInstallers))
	}

	Logger.Info("Successfully installed the filters.")
	return sessionLockErr // Return the error from the defer function
}

// InstallAll handles the "regolith install-all" command. It installs all of
// the filters and their dependencies from the filtersDefinitions list in the
// config.json file.
//
// The "force" parameter is a boolean that determines if the installation
// should be forced even if the filter is already installed.
//
// The "debug" parameter is a boolean that determines if the debug messages
// should be printed.
func InstallAll(force, update, debug, refreshFilters bool, env string) error {
	InitLogging(debug)
	defer ShutdownLogging()
	if err := loadEnvFileFromArg(env); err != nil {
		return burrito.WrapErrorf(err, loadEnvFileFromArgError, env)
	}
	Logger.Info("Installing filters...")
	configMap, err1 := LoadConfigAsMap()
	config, err2 := ConfigFromObject(configMap)
	if err := firstErr(err1, err2); err != nil {
		return burrito.WrapError(err, "Failed to load config.json.")
	}
	// Git is only needed for the filters hosted in Git repositories
	if !hasGit() {
		for _, filterDefinition := range config.FilterDefinitions {
			if _, ok := filterDefinition.(*RemoteFilterDefinition); ok {
				Logger.Warn(gitNotInstalledWarning)
				break
			}
		}
	}
	// Get dotRegolithPath
	dotRegolithPath, err := GetDotRegolith(".")
	if err != nil {
		return burrito.WrapError(
			err, "Unable to get the path to regolith cache folder.")
	}
	// Lock the session
	unlockSession, sessionLockErr := acquireSessionLock(dotRegolithPath)
	if sessionLockErr != nil {
		return burrito.WrapError(sessionLockErr, acquireSessionLockError)
	}
	defer func() { sessionLockErr = unlockSession() }()

	filtersToInstall := make(map[string]FilterInstaller, 0)
	remoteFilters := make(map[string]FilterInstaller, 0) // Used for updating the config
	if update {
		for filterName, filterDefinition := range config.FilterDefinitions {

			switch fd := filterDefinition.(type) {
			case *RemoteFilterDefinition:
				filterInstaller, err := FilterDefinitionFromTheInternet(
					fd.Url, fd.Id, "")
				if err != nil {
					return burrito.PassError(err)
				}
				filtersToInstall[filterName] = filterInstaller
				remoteFilters[filterName] = filterInstaller
			case *NpmFilterDefinition:
				filterInstaller, err := NpmFilterDefinitionFromTheRegistry(
					fd.Package, fd.Id, "")
				if err != nil {
					return burrito.PassError(err)
				}
				filterInstaller.VenvSlot = fd.VenvSlot
				filtersToInstall[filterName] = filterInstaller
				remoteFilters[filterName] = filterInstaller
			default:
				filtersToInstall[filterName] = fd
			}
		}
	} else {
		filtersToInstall = config.FilterDefinitions
	}
	// Install the filters
	err = installFilters(
		filtersToInstall, force, config.DataPath, dotRegolithPath, refreshFilters)
	if err != nil {
		return burrito.WrapError(err, "Could not install filters.")
	}
	// Update the config
	if update {
		err = addFiltersToConfig(configMap, remoteFilters, nil)
		if err != nil {
			return burrito.WrapError(err, "Failed to update the config file.")
		}
	}
	Logger.Info("Successfully installed the filters.")
	return sessionLockErr // Return the error from the defer function
}

// prepareRunContext prepares the context for the "regolith run" and
// "regolith watch" commands.
func prepareRunContext(profileName string, extraFilterArgs []string, debug bool, env string, unsafeMode bool, symlinkExport bool, disableSizeTimeCheck bool) (*RunContext, error) {
	InitLogging(debug)
	if err := loadEnvFileFromArg(env); err != nil {
		return nil, burrito.WrapErrorf(err, loadEnvFileFromArgError, env)
	}
	if profileName == "" {
		profileName = "default"
	}
	// Load the Config and the profile
	configJson, err := LoadConfigAsMap()
	if err != nil {
		return nil, burrito.WrapError(err, "Could not load \"config.json\".")
	}
	config, err := ConfigFromObject(configJson)
	if err != nil {
		return nil, burrito.WrapError(err, "Could not load \"config.json\".")
	}
	profile, ok := config.Profiles[profileName]
	if !ok {
		return nil, burrito.WrappedErrorf(
			"Profile %q does not exist in the configuration.", profileName)
	}
	// Get dotRegolithPath
	dotRegolithPath, err := GetDotRegolith(".")
	if err != nil {
		return nil, burrito.WrapError(
			err, "Unable to get the path to regolith cache folder.")
	}
	err = os.MkdirAll(dotRegolithPath, 0755)
	if err != nil {
		return nil, burrito.WrapErrorf(err, osMkdirError, dotRegolithPath)
	}
	// Check the filters of the profile
	err = CheckProfileImpl(profile, profileName, *config, nil, dotRegolithPath)
	if err != nil {
		return nil, err
	}
	path, _ := filepath.Abs(".")
	return &RunContext{
		Initial:              true,
		AbsoluteLocation:     path,
		Config:               config,
		Parent:               nil,
		Profile:              profileName,
		DotRegolithPath:      dotRegolithPath,
		Settings:             map[string]any{},
		ExtraArguments:       extraFilterArgs,
		UnsafeMode:           unsafeMode,
		SymlinkExport:        symlinkExport,
		DisableSizeTimeCheck: disableSizeTimeCheck,
	}, nil
}

// Run handles the "regolith run" command. It runs selected profile and exports
// created resource pack and behavior pack to the target destination.
func Run(profileName string, extraFilterArgs []string, debug bool, env string, unsafeMode bool, symlinkExport bool, disableSizeTimeCheck bool) error {
	// Get the context
	context, err := prepareRunContext(profileName, extraFilterArgs, debug, env, unsafeMode, symlinkExport, disableSizeTimeCheck)
	defer ShutdownLogging()
	if err != nil {
		return burrito.PassError(err)
	}
	// Lock the session
	unlockSession, sessionLockErr := acquireSessionLock(context.DotRegolithPath)
	if sessionLockErr != nil {
		return burrito.WrapError(sessionLockErr, acquireSessionLockError)
	}
	defer func() { sessionLockErr = unlockSession() }()
	if StaleSession {
		DistrustCaches(context)
	}
	// Run the profile
	err = RunProfile(*context)
	if err != nil {
		return burrito.WrapErrorf(err, "Failed to run profile %q", profileName)
	}
	Logger.Infof("Successfully ran the %q profile.", profileName)
	return sessionLockErr // Return the error from the defer function
}

// Watch handles the "regolith watch" command. It watches the project
// directories, and it runs selected profile and exports created resource pack
// and behavior pack to the target destination when the project changes.
func Watch(profileName string, extraFilterArgs []string, debug bool, env string, unsafeMode bool, symlinkExport bool, disableSizeTimeCheck bool) error {
	// Get the context
	context, err := prepareRunContext(profileName, extraFilterArgs, debug, env, unsafeMode, symlinkExport, disableSizeTimeCheck)
	defer ShutdownLogging()
	if err != nil {
		return burrito.PassError(err)
	}
	// Lock the session
	unlockSession, sessionLockErr := acquireSessionLock(context.DotRegolithPath)
	if sessionLockErr != nil {
		return burrito.WrapError(sessionLockErr, acquireSessionLockError)
	}
	defer func() { sessionLockErr = unlockSession() }()
	if StaleSession {
		DistrustCaches(context)
	}
	// Setup the channel for stopping the watching
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	// Run the profile
	err = context.StartWatchingSourceFiles()
	if err != nil {
		return burrito.PassError(err)
	}
	for { // Loop until program termination (CTRL+C)
		err = RunProfile(*context)
		if err != nil {
			Logger.Errorf(
				"Failed to run profile %q: %s",
				profileName, burrito.PassError(err).Error())
		} else {
			Logger.Infof("Successfully ran the %q profile.", profileName)
		}
		context.Initial = false
		Logger.Info("Press Ctrl+C to stop watching.")
		select {
		case <-context.interruption:
			// AwaitInterruption locks the goroutine with the interruption channel until
			// the Config is interrupted and returns the interruption message.
			Logger.Warn("Restarting...")
		case err := <-context.fileWatchingError:
			if err != nil {
				return burrito.WrapError(err, "Encountered an error during file watching")
			}
		case <-sigChan:
			return sessionLockErr // Return the error from the defer function
		}
	}
}

// ApplyFilter handles the "regolith apply-filter" command.
// ApplyFilter mode modifies RP and BP file in place (using source). The config and
// properties of the filter are passed via commandline.
func ApplyFilter(filterName string, filterArgs []string, debug bool, env string) error {
	InitLogging(debug)
	defer ShutdownLogging()
	if err := loadEnvFileFromArg(env); err != nil {
		return burrito.WrapErrorf(err, loadEnvFileFromArgError, env)
	}
	// Load the Config and the profile
	configJson, err := LoadConfigAsMap()
	if err != nil {
		return burrito.WrapError(err, "Could not load \"config.json\".")
	}
	config, err := ConfigFromObject(configJson)
	if err != nil {
		return burrito.WrapError(err, "Could not load \"config.json\".")
	}
	filterDefinition, ok := config.FilterDefinitions[filterName]
	if !ok {
		return burrito.WrappedErrorf(
			"Unable to find the filter on the \"filterDefinitions\" list "+
				"of the \"config.json\" file.\n"+
				"Filter name: %s", filterName)
	}
	// Get dotRegolithPath
	dotRegolithPath, err := GetDotRegolith(".")
	if err != nil {
		return burrito.WrapError(
			err, "Unable to get the path to regolith cache folder.")
	}
	err = os.MkdirAll(dotRegolithPath, 0755)
	if err != nil {
		return burrito.WrapErrorf(err, osMkdirError, dotRegolithPath)
	}
	// Lock the session
	unlockSession, sessionLockErr := acquireSessionLock(dotRegolithPath)
	if sessionLockErr != nil {
		return burrito.WrapError(sessionLockErr, acquireSessionLockError)
	}
	defer func() {
		// WARNING: sessionLockError is not reported in case of different errors.
		// This error is minor and other errors are way more important.
		sessionLockErr = unlockSession()
	}()

	// Create the filter
	runConfiguration := map[string]any{
		"arguments": filterArgs,
	}
	filterRunner, err := filterDefinition.CreateFilterRunner(runConfiguration, filterName)
	if err != nil {
		return burrito.WrapErrorf(err, createFilterRunnerError, filterName)
	}
	// Create run context
	path, _ := filepath.Abs(".")
	runContext := RunContext{
		Config:           config,
		Parent:           nil,
		Profile:          "[dynamic profile]",
		DotRegolithPath:  dotRegolithPath,
		interruption:     nil,
		AbsoluteLocation: path,
		Settings:         filterRunner.GetSettings(),
	}
	// Check the filter
	err = filterRunner.Check(runContext)
	if err != nil {
		return burrito.WrapErrorf(err, filterRunnerCheckError, filterName)
	}
	// Setup tmp directory
	err = SetupTmpFiles(runContext)
	if err != nil {
		return burrito.WrapErrorf(err, setupTmpFilesError, dotRegolithPath)
	}
	// Run the filter
	Logger.Infof("Running the \"%s\" filter.", filterName)
	_, err = filterRunner.Run(runContext)
	if err != nil {
		return burrito.WrapErrorf(err, filterRunnerRunError, filterName)
	}
	// Export files to the source files
	Logger.Info("Overwriting the source files.")
	err = InplaceExportProject(config, dotRegolithPath)
	if err != nil {
		return burrito.WrapError(
			err, "Failed to overwrite the source files with generated files.")
	}
	Logger.Infof("Successfully ran the \"%s\" filter.", filterName)
	return sessionLockErr
}

// Init handles the "regolith init" command. It initializes a new Regolith
// project in the current directory.
//
// The "debug" parameter is a boolean that determines if the debug messages
// should be printed.
func Init(debug, force bool, env string) error {
	InitLogging(debug)
	defer ShutdownLogging()
	if err := loadEnvFileFromArg(env); err != nil {
		return burrito.WrapErrorf(err, loadEnvFileFromArgError, env)
	}
	Logger.Info("Initializing Regolith project...")

	wd, err := os.Getwd()
	if err != nil {
		return burrito.WrapError(
			err, osGetwdError)
	}
	if files, err := GetMatchingDirContents(wd, disallowedFiles); err != nil {
		return burrito.WrapErrorf(
			err, "Failed to check if %s is an empty directory.", wd)
	} else if len(files) > 0 && !force {
		return burrito.WrappedErrorf(
			"Cannot initialize the project, because %s contains files, that will be overwritten on init.\n"+
				"If you want to proceed, use --force flag\n"+
				"Disallowed files and directories found: %s", wd, strings.Join(files, ", "))
	}
	err = CheckSuspiciousLocation()
	if err != nil {
		return burrito.WrapError(err, projectSuspiciousDirError)
	}
	os.WriteFile(".gitignore", []byte(GitIgnore), 0644)
	// Create new default configuration
	userConfig, err := getCombinedUserConfig()
	if err != nil {
		return burrito.WrapError(err, getUserConfigError)
	}
	jsonData := Config{
		Name:   "Project name",
		Author: *userConfig.Username,
		Packs: Packs{
			BehaviorFolder: "./packs/BP",
			ResourceFolder: "./packs/RP",
		},
		RegolithProject: RegolithProject{
			FormatVersion:     "1.9.0",
			DataPath:          "./packs/data",
			FilterDefinitions: map[string]FilterInstaller{},
			Profiles: map[string]Profile{
				"default": {
					FilterCollection: FilterCollection{
						Filters: []FilterRunner{},
					},
					ExportTarget: ExportTargets{
						{
							Target:   "development",
							Build:    "standard",
							ReadOnly: false,
						},
					},
				},
			},
		},
	}
	jsonBytes, _ := json.MarshalIndent(jsonData, "", "")
	// Add the schema property, this is a little hacky
	rawJsonData := make(map[string]any, 0)
	json.Unmarshal(jsonBytes, &rawJsonData)
	rawJsonData["$schema"] = "https://raw.githubusercontent.com/Bedrock-OSS/regolith-schemas/main/config/unified.json"
	jsonBytes, _ = json.MarshalIndent(rawJsonData, "", "\t")

	err = os.WriteFile(ConfigFilePath, jsonBytes, 0644)
	if err != nil {
		return burrito.WrapErrorf(err, "Failed to write data to %q", ConfigFilePath)
	}
	var ConfigurationFolders = []string{
		"packs",
		"packs/data",
		"packs/BP",
		"packs/RP",
		filepath.Join(".regolith", "cache/venvs"),
	}
	for _, folder := range ConfigurationFolders {
		err = os.MkdirAll(folder, 0755)
		if err != nil {
			Logger.Error("Could not create folder: %s", folder, err)
		}
	}

	Logger.Info("Regolith project initialized.")
	return nil
}

// Cleans the cache folder of regolith (.regolith in normal mode or a path in
// AppData). The path to clean is determined by the dotRegolithPath parameter.
// leaveEmptyPath determines if regolith should leave an empty folder at
// dotRegolithPath
func clean(dotRegolithPath string) error {
	err := os.RemoveAll(dotRegolithPath)
	if err != nil {
		return burrito.WrapErrorf(err, "failed to remove %q folder", dotRegolithPath)
	}
	return nil
}

func CleanCurrentProject() error {
	Logger.Infof("Cleaning cache...")

	// Clean .regolith
	Logger.Infof("Cleaning \".regolith\"...")
	err := clean(".regolith")
	if err != nil {
		return burrito.WrapErrorf(
			err, "Failed to clean the cache from \".regolith\".")
	}
	// Clean cache from AppData
	Logger.Infof("Cleaning the cache in application data folder...")
	dotRegolithPath, err := getAppDataDotRegolith(".")
	if err != nil {
		return burrito.WrapError(
			err, "Unable to get the path to regolith cache folder.")
	}
	err = clean(dotRegolithPath)
	if err != nil {
		return burrito.WrapErrorf(
			err, "Failed to clean the cache from %q.", dotRegolithPath)
	}
	Logger.Infof("Cache cleaned.")
	return nil
}

func CleanUserCache() error {
	Logger.Infof("Cleaning all Regolith cache files from user app data...")
	// App data enabled - use user cache dir
	userCache, err := os.UserCacheDir()
	if err != nil {
		return burrito.WrappedError(osUserCacheDirError)
	}
	regolithCacheFiles := filepath.Join(userCache, appDataProjectCachePath)
	Logger.Infof("Regolith cache files are located in: %s", regolithCacheFiles)
	err = os.RemoveAll(regolithCacheFiles)
	if err != nil {
		return burrito.WrapErrorf(err, "failed to remove %q folder", regolithCacheFiles)
	}
	os.MkdirAll(regolithCacheFiles, 0755)
	Logger.Infof("All regolith files cached in user app data cleaned.")
	return nil
}

func CleanFilterCache() error {
	Logger.Infof("Cleaning Regolith filter cache files from user app data...")
	// App data enabled - use user cache dir
	userCache, err := os.UserCacheDir()
	if err != nil {
		return burrito.WrappedError(osUserCacheDirError)
	}
	for _, cachePath := range []string{appDataFilterCachePath, appDataGhReleaseCachePath} {
		regolithCacheFiles := filepath.Join(userCache, cachePath)
		Logger.Infof("Regolith cache files are located in: %s", regolithCacheFiles)
		err = os.RemoveAll(regolithCacheFiles)
		if err != nil {
			return burrito.WrapErrorf(err, "failed to remove %q folder", regolithCacheFiles)
		}
		os.MkdirAll(regolithCacheFiles, 0755)
	}
	Logger.Infof("Regolith filter files cached in user app data cleaned.")
	return nil
}

// Clean handles the "regolith clean" command. It cleans the cache from the
// dotRegolithPath directory.
//
// The "debug" parameter is a boolean that determines if the debug messages
// should be printed.
func Clean(debug, userCache, filterCache bool, env string) error {
	InitLogging(debug)
	defer ShutdownLogging()
	if err := loadEnvFileFromArg(env); err != nil {
		return burrito.WrapErrorf(err, loadEnvFileFromArgError, env)
	}
	if userCache {
		return CleanUserCache()
	} else if filterCache {
		return CleanFilterCache()
	} else {
		return CleanCurrentProject()
	}
}

// UpdateResolvers handles the "regolith update-resolvers" command. It updates cached resolver repositories.
//
// The "debug" parameter is a boolean that determines if the debug messages
// should be printed.
func UpdateResolvers(debug bool, env string) error {
	InitLogging(debug)
	defer ShutdownLogging()
	if err := loadEnvFileFromArg(env); err != nil {
		return burrito.WrapErrorf(err, loadEnvFileFromArgError, env)
	}
	_, _, err := DownloadResolverMaps(true)
	return err
}

// manageUserConfigPrint is a helper function for ManageConfig used to print
// the specified value from the user configuration.
func manageUserConfigPrint(full bool, setting string) error {
	var err error // prevent shadowing
	configPath := ""
	userConfig := NewUserConfig()
	if full {
		userConfig, err = getCombinedUserConfig() // Combined config
		if err != nil {
			return burrito.WrapError(err, getUserConfigError)
		}
		fmt.Println("\nCOMBINED USER CONFIGURATION (CONFIG FILE + DEFAULTS):")
	} else { // Combined
		configPath, err = getGlobalUserConfigPath()
		if err != nil {
			return burrito.WrapError(err, getGlobalUserConfigPathError)
		}
		fmt.Printf("\nGLOBAL USER CONFIGURATION: %s\n", configPath)
		userConfig.fillWithFileData(configPath)
	}
	result, err := userConfig.stringPropertyValue(setting)
	if err != nil {
		return burrito.WrapErrorf(err, invalidUserConfigPropertyError, setting)
	}
	result = "\t" + strings.ReplaceAll(result, "\n", "\n\t") // Indent
	fmt.Println(result)
	return nil
}

// manageUserConfigPrintAll is a helper function for ManageConfig used to print
// whole user configuration.
func manageUserConfigPrintAll(full bool) error {
	var err error // prevent shadowing
	configPath := ""
	var userConfig *UserConfig
	if full {
		userConfig, err = getCombinedUserConfig() // Combined config
		if err != nil {
			return burrito.WrapError(err, getUserConfigError)
		}
		fmt.Println("\nCOMBINED USER CONFIGURATION (CONFIG FILE + DEFAULTS):")
	} else {
		configPath, err = getGlobalUserConfigPath()
		if err != nil {
			return burrito.WrapError(err, getGlobalUserConfigPathError)
		}
		fmt.Printf("\nUSER CONFIGURATION FROM FILE: %s\n", configPath)
		userConfig, err = getGlobalUserConfig()
		if err != nil {
			return burrito.WrapError(err, getUserConfigError)
		}
	}
	fmt.Println( // Print with additional indentation
		"\t" + strings.ReplaceAll(userConfig.String(), "\n", "\n\t"))
	return nil
}

// manageUserConfigEdit is a helper function for ManageConfig used to edit
// the specified value from the user configuration.
func manageUserConfigEdit(setting string, index int, key, value string) error {
	configPath, err := getGlobalUserConfigPath()
	if err != nil {
		return burrito.WrapError(err, getGlobalUserConfigPathError)
	}
	Logger.Infof("Editing user configuration.\n\tPath: %s", configPath)
	userConfig := NewUserConfig()
	userConfig.fillWithFileData(configPath)

	// Only list properties can use 'index'
	if setting != "resolvers" && index != -1 {
		return burrito.WrappedError(userSettingIncorrectIndexUseError)
	}
	// Only map properties can use 'key'
	if setting != "node_runner_override" && key != "" {
		return burrito.WrappedError(userSettingIncorrectKeyUseError)
	}

	switch setting {
	case "use_project_app_data_storage":
		boolValue, err := strconv.ParseBool(value)
		if err != nil {
			return burrito.WrapErrorf(err, "Invalid value for boolean property.\n"+
				"\tValue: %s", value)
		}
		userConfig.UseProjectAppDataStorage = &boolValue
	case "username":
		userConfig.Username = &value
	case "resolver_cache_update_cooldown":
		_, err = time.ParseDuration(value)
		if err != nil {
			return burrito.WrapErrorf(err, "Invalid value for duration property.\n"+
				"\tValue: %s", value)
		}
		userConfig.ResolverCacheUpdateCooldown = &value
	case "filter_cache_update_cooldown":
		_, err = time.ParseDuration(value)
		if err != nil {
			return burrito.WrapErrorf(err, "Invalid value for duration property.\n"+
				"\tValue: %s", value)
		}
		userConfig.FilterCacheUpdateCooldown = &value
	case "resolvers":
		if index == -1 {
			userConfig.Resolvers = append(userConfig.Resolvers, value)
		} else {
			if len(userConfig.Resolvers) <= index {
				return burrito.WrappedError("Index out of range.")
			}
			userConfig.Resolvers[index] = value
		}
		// Delete duplicates, removing items from the end
		resolversSet := make(map[string]struct{})
		for i := 0; i < len(userConfig.Resolvers); i++ {
			resolver := userConfig.Resolvers[i]
			if _, ok := resolversSet[resolver]; ok {
				userConfig.Resolvers = append(
					userConfig.Resolvers[:i], userConfig.Resolvers[i+1:]...)
				i--
			} else {
				resolversSet[resolver] = struct{}{}
			}
		}
	case "tmp_dir":
		userConfig.TmpDir = &value
	case "node_runner_override":
		if value != "nodejs" && value != "bun" && value != "deno" {
			return burrito.WrappedErrorf(
				"Invalid value for node_runner_override property.\n"+
					"Value: %s\n"+
					"Allowed values: nodejs, bun, deno", value)
		}
		if key == "" {
			return burrito.WrappedErrorf("Key is required for setting node_runner_override property.")
		}
		userConfig.NodeRunnerOverride[key] = value
	case "bun_runner":
		userConfig.BunRunner = &value
	case "deno_runner":
		userConfig.DenoRunner = &value
	case "dotnet_runner":
		userConfig.DotnetRunner = &value
	case "java_runner":
		userConfig.JavaRunner = &value
	case "nim_runner":
		userConfig.NimRunner = &value
	case "nimble_runner":
		userConfig.NimbleRunner = &value
	case "node_runner":
		userConfig.NodeRunner = &value
	case "npm_runner":
		userConfig.NpmRunner = &value
	case "python_runner":
		userConfig.PythonRunner = &value
	default:
		return burrito.WrappedErrorf(invalidUserConfigPropertyError, setting)
	}
	err = userConfig.dump(configPath)
	if err != nil {
		return burrito.WrapErrorf(err, userConfigDumpError, configPath)
	}
	return nil
}

// manageUserConfigDelete is a helper function for ManageConfig used to delete
// the specified value from the user configuration.
func manageUserConfigDelete(setting string, index int, key string) error {
	configPath, err := getGlobalUserConfigPath()
	if err != nil {
		return burrito.WrapError(err, getGlobalUserConfigPathError)
	}
	Logger.Infof("Editing user configuration.\n\tPath: %s", configPath)
	userConfig := NewUserConfig()
	userConfig.fillWithFileData(configPath)

	// Only list properties can use 'index'
	if setting != "resolvers" && index != -1 {
		return burrito.WrappedError(userSettingIncorrectIndexUseError)
	}
	// Only map properties can use 'key'
	if setting != "node_runner_override" && key != "" {
		return burrito.WrappedError(userSettingIncorrectKeyUseError)
	}

	switch setting {
	case "use_project_app_data_storage":
		userConfig.UseProjectAppDataStorage = nil
	case "username":
		userConfig.Username = nil
	case "resolvers":
		if index == -1 {
			userConfig.Resolvers = nil
		} else {
			if len(userConfig.Resolvers) <= index {
				return burrito.WrappedError("Index out of range.")
			}
			userConfig.Resolvers = append(
				userConfig.Resolvers[:index],
				userConfig.Resolvers[index+1:]...)
		}
	case "tmp_dir":
		userConfig.TmpDir = nil
	case "node_runner_override":
		// Don't allow deleting everything because it's too destructive, and
		// it could easily destroy someone's config by accident.
		if key == "" {
			return burrito.WrappedErrorf(
				"Providing <key> is required for deleting elements from the " +
					"node_runner_override setting.")
		}
		delete(userConfig.NodeRunnerOverride, key)
	case "bun_runner":
		userConfig.BunRunner = nil
	case "deno_runner":
		userConfig.DenoRunner = nil
	case "dotnet_runner":
		userConfig.DotnetRunner = nil
	case "java_runner":
		userConfig.JavaRunner = nil
	case "nim_runner":
		userConfig.NimRunner = nil
	case "nimble_runner":
		userConfig.NimbleRunner = nil
	case "node_runner":
		userConfig.NodeRunner = nil
	case "npm_runner":
		userConfig.NpmRunner = nil
	case "python_runner":
		userConfig.PythonRunner = nil
	default:
		return burrito.WrappedErrorf(invalidUserConfigPropertyError, setting)
	}
	err = userConfig.dump(configPath)
	if err != nil {
		return burrito.WrapErrorf(err, userConfigDumpError, configPath)
	}
	return nil
}

// ManageConfig handles the "regolith config" command. It can modify or
// print the user configuration
//   - debug - print debug messages
//   - global - modify global configuration
//   - local - modify local configuration
//   - delete - delete the specified value
//   - append - append a value to an array property of the configuration. Applies
//     only to the array properties
//   - index - the index of the value to modify. Applies only to the array
//     properties
//   - args - the arguments of the command, the length of the list must be 0, 1
//     or 2. The length determines the action of the command.
func ManageConfig(debug, full, delete, append bool, index int, args []string, env string) error {
	InitLogging(debug)
	defer ShutdownLogging()
	if err := loadEnvFileFromArg(env); err != nil {
		return burrito.WrapErrorf(err, loadEnvFileFromArgError, env)
	}
	var err error

	// Based on number of arguments, determine what to do
	if len(args) == 0 {
		// 0 ARGUMENTS - Print all

		// Check illegal flags
		if index != -1 {
			return burrito.WrappedError("Cannot use --index without a key.")
		}
		if delete {
			return burrito.WrappedError("Cannot use --delete without a key.")
		}
		if append {
			return burrito.WrappedError("Cannot use --append without a key.")
		}
		// Print all
		err = manageUserConfigPrintAll(full)
		if err != nil {
			return burrito.PassError(err)
		}
		return nil
	} else if len(args) == 1 {
		// 1 ARGUMENT - Print specific or delete

		// Check illegal flags
		if append {
			return burrito.WrappedError("Cannot use --append flag without a value.")
		}

		// Delete or print
		if delete {
			if full {
				return burrito.WrappedError("The --full flag is only valid for printing.")
			}
			err = manageUserConfigDelete(args[0], index, "")
			if err != nil {
				return burrito.PassError(err)
			}
		} else {
			if index != -1 {
				return burrito.WrappedError("The --index flag is not allowed for printing.")
			}
			err = manageUserConfigPrint(full, args[0])
			if err != nil {
				return burrito.PassError(err)
			}
		}
		return nil
	} else if len(args) == 2 {
		// 2 ARGUMENTS - Set or append

		// Check illegal flags
		if full {
			return burrito.WrappedError("The --full flag is only valid for printing.")
		}

		// Delete
		if delete {
			err = manageUserConfigDelete(args[0], index, args[1])
			if err != nil {
				return burrito.PassError(err)
			}
		} else {
			// Set or append
			err = manageUserConfigEdit(args[0], index, "", args[1])
			if err != nil {
				return burrito.PassError(err)
			}
		}
		return nil
	} else if len(args) == 3 {
		// 3 ARGUMENTS - Set (map property)

		// Check illegal flags
		if delete {
			return burrito.WrappedError("When using --delete, only one argument is allowed.")
		}
		if full {
			return burrito.WrappedError("The --full flag is only valid for printing.")
		}
		if append {
			return burrito.WrappedError("The --append flag is only valid for array properties.")
		}

		err = manageUserConfigEdit(args[0], index, args[1], args[2])
		if err != nil {
			return burrito.PassError(err)
		}
		return nil
	} else {
		return burrito.WrappedError("Too many arguments.")
	}
}
