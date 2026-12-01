package regolith

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/Bedrock-OSS/go-burrito/burrito"
	"golang.org/x/sync/errgroup"
)

const filterStatePath = "cache/filter_state"
const tmpStatePath = "cache/tmp_state.json"
const externalStatePath = "cache/external_state.json"

// FilterStateRoot is the absolute path to the folder with the cache folders
// of the filters. Every filter gets its own subfolder that Regolith never
// cleans, and the path to it in the FILTER_CACHE_DIR environment variable.
var FilterStateRoot string

// CacheableFilters has the IDs of the filters marked as "cacheable" in the
// filter definitions of config.json.
var CacheableFilters = map[string]bool{}

// FilterExtraInputs has the absolute paths from the "extraInputs" lists of
// the filter definitions of config.json: the files and folders outside the
// tmp directory that the filter reads.
var FilterExtraInputs = map[string][]string{}

// FilterStaticInputs has the "inputs" lists of the filter definitions of
// config.json. They are used instead of the inputs.json of the filter.
var FilterStaticInputs = map[string][]string{}

type tmpFile struct {
	Size    int64  `json:"size"`
	ModTime int64  `json:"modTime"`
	Hash    string `json:"hash"`
}

// TmpState is what Regolith knows about the files in the tmp directory,
// keyed by the path relative to it, with forward slashes.
var TmpState map[string]tmpFile

// TmpStateFresh tells that nothing touched the tmp directory since TmpState
// was brought up to date, so the next filter doesn't have to scan it.
var TmpStateFresh bool

// ExternalState is the same for the inputs outside the tmp directory, keyed
// by the absolute path.
var ExternalState map[string]tmpFile

type filterCacheState struct {
	Key string `json:"key"`
	// Inputs is the list of paths the filter said it reads. Nil means that
	// the filter didn't say anything, so everything counts.
	Inputs  []string          `json:"inputs"`
	Outputs map[string]string `json:"outputs"`
	Deleted []string          `json:"deleted"`
}

func FilterStateDir(filterId string) string {
	return filepath.Join(FilterStateRoot, ShortFilterName(filterId))
}

func loadFileStates(dotRegolithPath string) {
	TmpState = make(map[string]tmpFile)
	ExternalState = make(map[string]tmpFile)
	data, err := os.ReadFile(filepath.Join(dotRegolithPath, tmpStatePath))
	if err == nil && json.Unmarshal(data, &TmpState) != nil {
		TmpState = make(map[string]tmpFile)
	}
	data, err = os.ReadFile(filepath.Join(dotRegolithPath, externalStatePath))
	if err == nil && json.Unmarshal(data, &ExternalState) != nil {
		ExternalState = make(map[string]tmpFile)
	}
}

// DistrustCaches forgets everything Regolith remembers about the files it
// wrote and makes this run copy every file again. It's used after a run that
// didn't end properly, because its files may be incomplete.
func DistrustCaches(context *RunContext) {
	Logger.Warn("The previous run didn't end properly. Running without the cached data.")
	context.DisableSizeTimeCheck = true
	os.Remove(filepath.Join(context.DotRegolithPath, ExportHashesPath))
	os.Remove(filepath.Join(context.DotRegolithPath, tmpStatePath))
	os.Remove(filepath.Join(context.DotRegolithPath, externalStatePath))
	TmpState = nil
	stateRoot := filepath.Join(context.DotRegolithPath, filterStatePath)
	entries, _ := os.ReadDir(stateRoot)
	for _, entry := range entries {
		os.Remove(filepath.Join(stateRoot, entry.Name(), "state.json"))
		os.RemoveAll(filepath.Join(stateRoot, entry.Name(), "outputs"))
	}
}

func DumpFileStates(dotRegolithPath string) error {
	if TmpState == nil || !IsExperimentEnabled(FilterCache) {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(dotRegolithPath, "cache"), 0755); err != nil {
		return err
	}
	data, _ := json.Marshal(TmpState)
	if err := os.WriteFile(filepath.Join(dotRegolithPath, tmpStatePath), data, 0644); err != nil {
		return err
	}
	data, _ = json.Marshal(ExternalState)
	return os.WriteFile(filepath.Join(dotRegolithPath, externalStatePath), data, 0644)
}

// externalInputs returns the absolute paths the filter reads outside the tmp
// directory: "extraInputs" of its definition and the absolute paths from
// its inputs.json.
func externalInputs(filter FilterRunner, inputs []string) []string {
	result := []string{}
	for _, member := range cacheMembers(filter) {
		result = append(result, FilterExtraInputs[member.GetId()]...)
	}
	for _, input := range inputs {
		if filepath.IsAbs(input) {
			result = append(result, input)
		}
	}
	return result
}

// hashExternalInputs returns a text with the hash of every file in the
// given files and folders. Only the files with a different size or
// modification time are read.
func hashExternalInputs(paths []string) (string, error) {
	lines := []string{}
	for _, root := range paths {
		if _, err := os.Stat(root); err != nil {
			lines = append(lines, root+" missing")
			continue
		}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			file := tmpFile{Size: info.Size(), ModTime: info.ModTime().UnixNano()}
			old, ok := ExternalState[path]
			if ok && old.Size == file.Size && old.ModTime == file.ModTime {
				file = old
			} else if file.Hash, err = hashFile(path); err != nil {
				return err
			}
			ExternalState[path] = file
			lines = append(lines, path+" "+file.Hash)
			return nil
		})
		if err != nil {
			return "", burrito.WrapErrorf(err, osWalkError, root)
		}
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n"), nil
}

// scanTmp brings TmpState up to date with the tmp directory. Only the files
// with a different size or modification time are read.
func scanTmp(absTmpPath string) error {
	seen := make(map[string]tmpFile)
	var lock sync.Mutex
	g := errgroup.Group{}
	g.SetLimit(16)
	for _, root := range []string{"BP", "RP", "data"} {
		err := filepath.WalkDir(filepath.Join(absTmpPath, root), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(absTmpPath, path)
			rel = filepath.ToSlash(rel)
			file := tmpFile{Size: info.Size(), ModTime: info.ModTime().UnixNano()}
			old, ok := TmpState[rel]
			if ok && old.Size == file.Size && old.ModTime == file.ModTime {
				lock.Lock()
				seen[rel] = old
				lock.Unlock()
				return nil
			}
			g.Go(func() error {
				hash, err := hashFile(path)
				if err != nil {
					return err
				}
				file.Hash = hash
				lock.Lock()
				seen[rel] = file
				lock.Unlock()
				return nil
			})
			return nil
		})
		if err != nil {
			g.Wait()
			return burrito.WrapErrorf(err, osWalkError, root)
		}
	}
	if err := g.Wait(); err != nil {
		return burrito.WrapErrorf(err, fileReadError, absTmpPath)
	}
	TmpState = seen
	return nil
}

// inputMatcher answers whether a file of the tmp directory is one of the
// inputs. An input is a file, a folder or a pattern, where "*" stands for
// any text inside one name and "**/" for any number of folders.
type inputMatcher struct {
	everything bool
	paths      map[string]bool
	patterns   []*regexp.Regexp
}

func inputPattern(input string) *regexp.Regexp {
	pattern := regexp.QuoteMeta(input)
	pattern = strings.ReplaceAll(pattern, `\*\*/`, "(.*/)?")
	pattern = strings.ReplaceAll(pattern, `\*`, "[^/]*")
	return regexp.MustCompile("^" + pattern + "$")
}

func newInputMatcher(inputs []string) inputMatcher {
	matcher := inputMatcher{everything: inputs == nil, paths: map[string]bool{}}
	for _, input := range inputs {
		if strings.Contains(input, "*") {
			matcher.patterns = append(matcher.patterns, inputPattern(input))
		} else {
			matcher.paths[input] = true
		}
	}
	return matcher
}

func (m *inputMatcher) matches(path string) bool {
	if m.everything || m.paths[path] {
		return true
	}
	for i := 0; i < len(path); i++ {
		if path[i] == '/' && m.paths[path[:i]] {
			return true
		}
	}
	for _, pattern := range m.patterns {
		if pattern.MatchString(path) {
			return true
		}
	}
	return false
}

// filterCacheKey is the hash of everything that decides what the filter
// writes: the filter itself and the files it reads.
func filterCacheKey(identity string, inputs []string, state map[string]tmpFile) string {
	h := sha256.New()
	h.Write([]byte(identity))
	matcher := newInputMatcher(inputs)
	for _, path := range slices.Sorted(maps.Keys(state)) {
		if matcher.matches(path) {
			fmt.Fprintf(h, "\n%s %s", path, state[path].Hash)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func asyncGroupId(f *AsyncFilter) string {
	ids := make([]string, len(f.AsyncFilters))
	for i, child := range f.AsyncFilters {
		ids[i] = child.GetId()
	}
	return "async_" + strings.Join(ids, "+")
}

func isCacheable(filter FilterRunner, dotRegolithPath string) bool {
	switch f := filter.(type) {
	case *ProfileFilter:
		return false
	case *AsyncFilter:
		for _, child := range f.AsyncFilters {
			if !isCacheable(child, dotRegolithPath) {
				return false
			}
		}
		return len(f.AsyncFilters) > 0
	case *RemoteFilter:
		if CacheableFilters[f.Id] {
			return true
		}
		config, err := loadFilterConfig(filepath.Join(f.GetDownloadPath(dotRegolithPath), "filter.json"))
		if err != nil {
			return false
		}
		cacheable, _ := config["cacheable"].(bool)
		return cacheable
	}
	return CacheableFilters[filter.GetId()]
}

// filterIdentity describes the filter: its definition, arguments, settings
// and version. A local filter also counts the content of its script.
func filterIdentity(filter FilterRunner, context RunContext) (string, error) {
	switch f := filter.(type) {
	case *AsyncFilter:
		result := ""
		for _, child := range f.AsyncFilters {
			identity, err := filterIdentity(child, context)
			if err != nil {
				return "", err
			}
			disabled, err := child.IsDisabled(context)
			if err != nil {
				return "", burrito.WrapErrorf(err, "Failed to check if filter is disabled")
			}
			result += fmt.Sprintf("%s disabled=%v\n", identity, disabled)
		}
		return result, nil
	case *RemoteFilter:
		version, err := f.GetCachedVersion(context.DotRegolithPath)
		if err != nil {
			return "", burrito.PassError(err)
		}
		return fmt.Sprintf("%+v %s", *f, *version), nil
	}
	identity := fmt.Sprintf("%+v", reflect.ValueOf(filter).Elem().Interface())
	script := reflect.ValueOf(filter).Elem().FieldByName("Definition").FieldByName("Script")
	if script.IsValid() && script.String() != "" {
		hash, err := hashFile(filepath.Join(context.AbsoluteLocation, script.String()))
		if err != nil {
			return "", burrito.WrapErrorf(err, fileReadError, script.String())
		}
		identity += " " + hash
	}
	return identity, nil
}

// cacheMembers returns the filters cached together: the filters of an async
// group or the filter itself.
// staticDeclarations describes the "inputs" and "extraInputs" lists of the
// filter definitions, which are a part of what the cached output depends on.
func staticDeclarations(filter FilterRunner) string {
	result := ""
	for _, member := range cacheMembers(filter) {
		inputs, ok := FilterStaticInputs[member.GetId()]
		result += fmt.Sprintf(" inputs=%v %q extraInputs=%q", ok, inputs, FilterExtraInputs[member.GetId()])
	}
	return result
}

func cacheMembers(filter FilterRunner) []FilterRunner {
	if f, ok := filter.(*AsyncFilter); ok {
		return f.AsyncFilters
	}
	return []FilterRunner{filter}
}

func inputsFile(filter FilterRunner) string {
	return filepath.Join(FilterStateDir(filter.GetId()), "inputs.json")
}

// declaredInputs returns what the filter reads: "inputs" of its definition
// or else the inputs.json it wrote. If any filter of an async group has
// neither, or its inputs.json is broken, everything counts as the input.
func declaredInputs(filter FilterRunner) []string {
	result := []string{}
	for _, member := range cacheMembers(filter) {
		inputs, ok := FilterStaticInputs[member.GetId()]
		if !ok {
			data, err := os.ReadFile(inputsFile(member))
			if err != nil {
				return nil
			}
			if err := json.Unmarshal(data, &inputs); err != nil {
				Logger.Warnf("Failed to parse %s, assuming that the filter reads everything.", inputsFile(member))
				return nil
			}
		}
		for _, input := range inputs {
			if filepath.IsAbs(input) {
				result = append(result, filepath.Clean(input))
				continue
			}
			result = append(result, filepath.ToSlash(filepath.Clean(input)))
		}
	}
	return result
}

func replayFilterOutput(stateDir, absTmpPath string, state filterCacheState) error {
	for _, path := range state.Deleted {
		target := filepath.Join(absTmpPath, path)
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			return burrito.WrapErrorf(err, osRemoveError, target)
		}
		delete(TmpState, path)
	}
	for path, hash := range state.Outputs {
		target := filepath.Join(absTmpPath, path)
		if info, err := os.Stat(target); err == nil && info.IsDir() {
			if err := os.RemoveAll(target); err != nil {
				return burrito.WrapErrorf(err, osRemoveError, target)
			}
		}
		if err := copyFile(filepath.Join(stateDir, "outputs", path), target, false); err != nil {
			return burrito.PassError(err)
		}
		info, err := os.Stat(target)
		if err != nil {
			return burrito.WrapErrorf(err, osStatErrorAny, target)
		}
		TmpState[path] = tmpFile{info.Size(), info.ModTime().UnixNano(), hash}
	}
	return nil
}

// saveFilterOutput stores the files the filter wrote. The files that the
// previous run stored with the same content stay as they are.
func saveFilterOutput(stateDir, absTmpPath string, state, old filterCacheState) error {
	outputsDir := filepath.Join(stateDir, "outputs")
	statePath := filepath.Join(stateDir, "state.json")
	if err := os.Remove(statePath); err != nil && !os.IsNotExist(err) {
		return burrito.WrapErrorf(err, osRemoveError, statePath)
	}
	if old.Outputs == nil {
		if err := os.RemoveAll(outputsDir); err != nil {
			return burrito.WrapErrorf(err, osRemoveError, outputsDir)
		}
	}
	for path := range old.Outputs {
		if _, ok := state.Outputs[path]; ok {
			continue
		}
		stored := filepath.Join(outputsDir, path)
		if err := os.Remove(stored); err != nil && !os.IsNotExist(err) {
			return burrito.WrapErrorf(err, osRemoveError, stored)
		}
	}
	g := errgroup.Group{}
	g.SetLimit(16)
	for path, hash := range state.Outputs {
		g.Go(func() error {
			stored := filepath.Join(outputsDir, path)
			if old.Outputs[path] == hash {
				if _, err := os.Stat(stored); err == nil {
					return nil
				}
			}
			return copyFile(filepath.Join(absTmpPath, path), stored, false)
		})
	}
	if err := g.Wait(); err != nil {
		return burrito.PassError(err)
	}
	data, _ := json.Marshal(state)
	if err := os.WriteFile(statePath, data, 0644); err != nil {
		return burrito.WrapErrorf(err, fileWriteError, statePath)
	}
	return nil
}

// RunFilterCached runs the filter, unless it's cacheable and nothing it
// depends on changed since the last run. Then the files it wrote and deleted
// last time are replayed instead.
func RunFilterCached(filter FilterRunner, context RunContext) (bool, error) {
	if !IsExperimentEnabled(FilterCache) || context.SymlinkExport ||
		!isCacheable(filter, context.DotRegolithPath) {
		if _, ok := filter.(*ProfileFilter); !ok {
			TmpStateFresh = false
		}
		return filter.Run(context)
	}
	absTmpPath, err := GetAbsoluteWorkingDirectory(context.DotRegolithPath)
	if err != nil {
		return false, burrito.WrapError(err, getAbsoluteWorkingDirectoryError)
	}
	stateDir := FilterStateDir(filter.GetId())
	if f, ok := filter.(*AsyncFilter); ok {
		stateDir = FilterStateDir(asyncGroupId(f))
	}
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		return false, burrito.WrapErrorf(err, osMkdirError, stateDir)
	}
	if TmpState == nil {
		loadFileStates(context.DotRegolithPath)
	}
	if !TmpStateFresh {
		if err := scanTmp(absTmpPath); err != nil {
			return false, burrito.PassError(err)
		}
		TmpStateFresh = true
	}
	identity, err := filterIdentity(filter, context)
	if err != nil {
		return false, burrito.PassError(err)
	}
	identity += staticDeclarations(filter)

	var old filterCacheState
	data, err := os.ReadFile(filepath.Join(stateDir, "state.json"))
	upToDate := false
	if err == nil && json.Unmarshal(data, &old) == nil {
		external, err := hashExternalInputs(externalInputs(filter, old.Inputs))
		if err != nil {
			return false, burrito.PassError(err)
		}
		upToDate = old.Key == filterCacheKey(identity+external, old.Inputs, TmpState)
	}
	if upToDate {
		Logger.Infof("Nothing changed for this filter, using its cached output (%d files).", len(old.Outputs))
		if err := replayFilterOutput(stateDir, absTmpPath, old); err != nil {
			return false, burrito.WrapErrorf(
				err, "Failed to copy the cached output of the filter.\n"+
					"Delete this folder to make the filter run again: %s", stateDir)
		}
		return false, nil
	}

	before := TmpState
	TmpStateFresh = false
	for _, member := range cacheMembers(filter) {
		os.Remove(inputsFile(member))
	}
	interrupted, err := filter.Run(context)
	if err != nil || interrupted {
		return interrupted, err
	}
	if err := scanTmp(absTmpPath); err != nil {
		return false, burrito.PassError(err)
	}
	TmpStateFresh = true
	state := filterCacheState{Outputs: map[string]string{}, Deleted: []string{}}
	for path, file := range TmpState {
		if old, ok := before[path]; !ok || old.Hash != file.Hash || old.ModTime != file.ModTime {
			state.Outputs[path] = file.Hash
		}
	}
	for path := range before {
		if _, ok := TmpState[path]; !ok {
			state.Deleted = append(state.Deleted, path)
		}
	}
	state.Inputs = declaredInputs(filter)
	external, err := hashExternalInputs(externalInputs(filter, state.Inputs))
	if err != nil {
		return false, burrito.PassError(err)
	}
	state.Key = filterCacheKey(identity+external, state.Inputs, before)
	return false, saveFilterOutput(stateDir, absTmpPath, state, old)
}

