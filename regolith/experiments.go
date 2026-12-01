package regolith

import "slices"

type Experiment int

type ExperimentInfo struct {
	Name        string
	Description string
}

const (
	// ExportHash compares the content of the files before exporting them
	ExportHash Experiment = iota
	// NoSync skips flushing every copied file to the disk
	NoSync
	// FilterCache replays the output of the cacheable filters when nothing
	// they depend on changed
	FilterCache
)

// The descriptions shouldn't be too wide, the text with their description is
// indented a lot.
const exportHashDesc = `
Skips exporting the files that have the same content as the files
exported by the previous run, even if their modification time is
different. This experiment applies to 'run' and 'watch' commands.
`

const noSyncDesc = `
Copies files without waiting for every one of them to be flushed to
the disk. A power loss during a run may leave broken files in the
export target.
`

const filterCacheDesc = `
Skips the filters marked as "cacheable" when the files they read,
their settings and their version are the same as in the previous
run, and copies their previous output instead. A filter can list
the files it reads in "inputs.json" in its FILTER_CACHE_DIR folder.
`

var AvailableExperiments = map[Experiment]ExperimentInfo{
	ExportHash:  {"export_hash", exportHashDesc},
	NoSync:      {"no_sync", noSyncDesc},
	FilterCache: {"filter_cache", filterCacheDesc},
}

var EnabledExperiments []string

func IsExperimentEnabled(exp Experiment) bool {
	if EnabledExperiments == nil {
		return false
	}
	return slices.Contains(EnabledExperiments, AvailableExperiments[exp].Name)
}
