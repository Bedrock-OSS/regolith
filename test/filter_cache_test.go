package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Bedrock-OSS/regolith/regolith"
)

const cacheConfigTemplate = `{
	"name": "cachetest", "author": "Bedrock-OSS",
	"packs": {"behaviorPack": "./packs/BP", "resourcePack": "./packs/RP"},
	"regolith": {
		"dataPath": "./packs/data",
		"filterDefinitions": {DEFINITIONS},
		"profiles": {PROFILES}
	}
}`

const cacheExport = `"export": {"target": "local"}`

// writeFiles writes the files of a test project. The keys are paths relative
// to the current directory.
func writeFiles(t *testing.T, files map[string]string) {
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func cacheConfig(definitions, profiles string) string {
	config := strings.Replace(cacheConfigTemplate, "{DEFINITIONS}", "{"+definitions+"}", 1)
	return strings.Replace(config, "{PROFILES}", "{"+profiles+"}", 1)
}

// prepareCacheProject creates an empty project with the given files in the
// testing directory, moves there and turns the filter_cache experiment on.
func prepareCacheProject(t *testing.T, files map[string]string) {
	wd := getWdOrFatal(t)
	experiments := regolith.EnabledExperiments
	t.Cleanup(func() {
		os.Chdir(wd)
		regolith.EnabledExperiments = experiments
	})
	os.Chdir(prepareTestDirectory(t.Name(), t))
	regolith.EnabledExperiments = []string{"filter_cache"}
	regolith.TmpState = nil
	for _, dir := range []string{"packs/BP", "packs/RP", "packs/data"} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	writeFiles(t, files)
}

func runCacheProfile(t *testing.T, profile string) {
	if err := regolith.Run(profile, []string{}, true, "", false, false, false); err != nil {
		t.Fatalf("'regolith run %s' failed: %v", profile, err)
	}
}

// exported returns the content of a file of the exported behavior pack, or
// "<missing>".
func exported(path string) string {
	data, err := os.ReadFile(filepath.Join("build/cachetest_bp", path))
	if err != nil {
		return "<missing>"
	}
	return string(data)
}

func assertExported(t *testing.T, path, expected string) {
	t.Helper()
	if content := exported(path); content != expected {
		t.Errorf("exported %s is %q, expected %q", path, content, expected)
	}
}

const writeArgFilter = `
import sys, json
name = json.loads(sys.argv[1])["name"]
open("BP/" + name + ".txt", "w").write(name)
`

// TestFilterCacheAsyncGroupConditions checks that an async group whose
// filters are enabled by different profiles isn't replayed from the run of
// the other profile.
func TestFilterCacheAsyncGroupConditions(t *testing.T) {
	group := `"filters": [{"asyncFilters": [
		{"filter": "write", "settings": {"name": "one"}, "when": "profile == 'first'"},
		{"filter": "write", "settings": {"name": "two"}, "when": "profile == 'second'"}
	]}], ` + cacheExport
	prepareCacheProject(t, map[string]string{
		"filters/write.py": writeArgFilter,
		"config.json": cacheConfig(
			`"write": {"runWith": "python", "script": "./filters/write.py", "cacheable": true}`,
			`"first": {`+group+`}, "second": {`+group+`}`),
	})
	runCacheProfile(t, "first")
	assertExported(t, "one.txt", "one")
	assertExported(t, "two.txt", "<missing>")
	runCacheProfile(t, "second")
	assertExported(t, "one.txt", "<missing>")
	assertExported(t, "two.txt", "two")
	runCacheProfile(t, "first")
	assertExported(t, "one.txt", "one")
	assertExported(t, "two.txt", "<missing>")
}

const joinFilter = `
open("BP/out.txt", "w").write(open("data/a.txt").read() + open("data/b.txt").read())
`

func joinConfig(inputs string) string {
	return cacheConfig(
		`"join": {"runWith": "python", "script": "./filters/join.py", "cacheable": true, "inputs": `+inputs+`}`,
		`"default": {"filters": [{"filter": "join"}], `+cacheExport+`}`)
}

// TestFilterCacheStaticInputsChanged checks that changing the "inputs" list
// of a filter definition makes the filter run again.
func TestFilterCacheStaticInputsChanged(t *testing.T) {
	prepareCacheProject(t, map[string]string{
		"filters/join.py":  joinFilter,
		"packs/data/a.txt": "a1",
		"packs/data/b.txt": "b1",
		"config.json":      joinConfig(`["data/a.txt"]`),
	})
	runCacheProfile(t, "default")
	assertExported(t, "out.txt", "a1b1")
	writeFiles(t, map[string]string{
		"packs/data/b.txt": "b2",
		"config.json":      joinConfig(`["data/a.txt", "data/b.txt"]`),
	})
	runCacheProfile(t, "default")
	assertExported(t, "out.txt", "a1b2")
	writeFiles(t, map[string]string{"packs/data/b.txt": "b3"})
	runCacheProfile(t, "default")
	assertExported(t, "out.txt", "a1b3")
}

const generateFilter = `
open("BP/generated.txt", "w").write("GENERATED " + open("data/config.txt").read())
`

// TestFilterCacheSameContentOutput checks that a file the filter overwrites
// with the content it already had is still treated as its output.
func TestFilterCacheSameContentOutput(t *testing.T) {
	prepareCacheProject(t, map[string]string{
		"filters/generate.py":    generateFilter,
		"packs/data/config.txt":  "1",
		"packs/BP/generated.txt": "GENERATED 1",
		"config.json": cacheConfig(
			`"generate": {"runWith": "python", "script": "./filters/generate.py", "cacheable": true, "inputs": ["data/config.txt"]}`,
			`"default": {"filters": [{"filter": "generate"}], `+cacheExport+`}`),
	})
	runCacheProfile(t, "default")
	assertExported(t, "generated.txt", "GENERATED 1")
	writeFiles(t, map[string]string{"packs/BP/generated.txt": "EDITED BY HAND"})
	runCacheProfile(t, "default")
	assertExported(t, "generated.txt", "GENERATED 1")
}

const swapFilter = `
import os, shutil
os.remove("BP/file_to_dir")
os.mkdir("BP/file_to_dir")
open("BP/file_to_dir/inside.txt", "w").write("inside")
shutil.rmtree("BP/dir_to_file")
open("BP/dir_to_file", "w").write("file now")
`

// TestFilterCacheFileDirectorySwap checks that replaying the cached output
// works when the filter replaced a file with a directory and a directory
// with a file.
func TestFilterCacheFileDirectorySwap(t *testing.T) {
	prepareCacheProject(t, map[string]string{
		"filters/swap.py":                 swapFilter,
		"packs/BP/file_to_dir":            "file",
		"packs/BP/dir_to_file/inside.txt": "inside",
		"config.json": cacheConfig(
			`"swap": {"runWith": "python", "script": "./filters/swap.py", "cacheable": true}`,
			`"default": {"filters": [{"filter": "swap"}], `+cacheExport+`}`),
	})
	for run := 1; run <= 2; run++ {
		runCacheProfile(t, "default")
		assertExported(t, "file_to_dir/inside.txt", "inside")
		assertExported(t, "dir_to_file", "file now")
	}
}
