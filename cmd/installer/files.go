package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	nodev1 "github.com/laravel/zeropod/api/node/v1"
	v1 "github.com/laravel/zeropod/api/shim/v1"
)

// manifest lists the installed files, relative to the opt path, so that an
// uninstall removes those and nothing else.
const manifest = "etc/zeropod-files"

// replaceFile writes data to path through a rename, so that the old file stays
// whole until the new one is complete.
func replaceFile(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// moveInstalled renames everything in staging to the same place in opt, the
// libraries before the binaries which need them.
func moveInstalled(staging, opt string) error {
	var files []string
	err := filepath.WalkDir(staging, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(staging, path)
		files = append(files, rel)
		return err
	})
	if err != nil {
		return err
	}
	slices.SortStableFunc(files, func(a, b string) int {
		return boolToInt(strings.HasPrefix(a, binPath)) - boolToInt(strings.HasPrefix(b, binPath))
	})
	for _, rel := range files {
		dest := filepath.Join(opt, rel)
		if err := os.MkdirAll(filepath.Dir(dest), os.ModePerm); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(staging, rel), dest); err != nil {
			return err
		}
	}
	return recordInstalled(opt, files...)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func installedFiles(opt string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(opt, manifest))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(data)), nil
}

func recordInstalled(opt string, names ...string) error {
	files, err := installedFiles(opt)
	if err != nil {
		return err
	}
	files = append(files, names...)
	slices.Sort(files)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(opt, manifest)), os.ModePerm); err != nil {
		return err
	}
	return replaceFile(filepath.Join(opt, manifest), []byte(strings.Join(slices.Compact(files), "\n")+"\n"), 0644)
}

// removeInstalled removes the files of this and of older installs, which did
// not record what they installed. Directories are left in place.
func removeInstalled(opt string) error {
	files, err := installedFiles(opt)
	if err != nil {
		return err
	}
	files = append(files,
		filepath.Join(binPath, shimBinaryName),
		filepath.Join(binPath, nodev1.NetinfoBinary),
		filepath.Join(binPath, "criu"),
		filepath.Join(binPath, "tar"),
		filepath.Join(v1.ConfigDir, v1.ConfigFileName),
		manifest,
	)
	for _, name := range files {
		if !filepath.IsLocal(name) {
			continue
		}
		if err := os.Remove(filepath.Join(opt, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
