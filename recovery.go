package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// A crash or power loss leaves private work in staging/ and incoming/. It is
// never the served copy of a release: publishing moves a finished tree into
// public/, and only deletion moves a release out of it.

// lockDataDirectory keeps a second service from removing the files of this one.
// The lock lasts until the returned file is closed or the process exits, and
// leaves the admin commands free.
func lockDataDirectory(s *store) (*os.File, error) {
	f, err := os.OpenFile(s.staging, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another agent-fileserver service is using this data directory; stop it first")
		}
		return nil, fmt.Errorf("could not lock the data directory: %w", err)
	}
	return f, nil
}

// removeLeftovers reclaims the disk space of what a crash left behind. The
// caller holds the data directory lock and has not started work of its own.
// Failures are logged; none of them matters enough to stop the service.
func removeLeftovers(s *store, incoming string) {
	for _, d := range []struct {
		path     string
		leftover func(string, fs.FileMode) bool
	}{{s.staging, stagingLeftover}, {incoming, incomingLeftover}} {
		entries, err := os.ReadDir(d.path)
		if err != nil {
			auditLine("recover", 500, "", "", "could not list crash leftovers")
		}
		for _, e := range entries {
			if !d.leftover(e.Name(), e.Type()) {
				continue
			}
			p := filepath.Join(d.path, e.Name())
			if e.IsDir() {
				err = removePrivateTree(p) // never follows links
			} else {
				err = os.Remove(p)
			}
			if err != nil {
				auditLine("recover", 500, "", "", "could not remove a crash leftover")
			}
		}
	}
	removeViewLeftovers(s)
}

// removeViewLeftovers removes the commented copies that no manifest selects,
// left in content trees by a crash. An unreadable release is left alone.
func removeViewLeftovers(s *store) {
	failed := func() { auditLine("recover", 500, "", "", "could not remove a crash leftover") }
	unlock, err := s.lock()
	if err != nil {
		failed()
		return
	}
	defer unlock()
	entries, err := os.ReadDir(s.public)
	if err != nil {
		failed()
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !validToken(e.Name()) {
			continue
		}
		m, err := s.activeManifest(e.Name())
		if err != nil {
			continue
		}
		if m.Comments && !s.copyIntact(m) {
			auditLine("recover", 500, "", "", "damaged commented copy")
		}
		container := filepath.Join(s.public, m.Token)
		trees := []string{container}
		revisions := filepath.Join(container, ".revisions")
		if st, err := os.Lstat(revisions); err == nil && st.IsDir() {
			old, err := os.ReadDir(revisions)
			if err != nil {
				failed()
			}
			for _, r := range old {
				tree := filepath.Join(revisions, r.Name(), m.Token)
				if st, err := os.Lstat(filepath.Dir(tree)); err != nil || !st.IsDir() || !validToken(r.Name()) {
					continue
				}
				if st, err := os.Lstat(tree); err == nil && st.IsDir() {
					trees = append(trees, tree)
				}
			}
		}
		for _, tree := range trees {
			selected := ""
			if tree == s.releaseDir(m) {
				selected = m.View
			}
			if err := removeViews(tree, func(name string) bool { return name != selected }); err != nil {
				failed()
			}
		}
	}
}

// stagingLeftover reports whether an entry of staging/ is the publisher's or
// the deletion's own work: exactly its name, with the type it creates.
func stagingLeftover(name string, mode fs.FileMode) bool {
	if n, ok := strings.CutPrefix(name, "release-"); ok {
		return mode.IsDir() && tempSuffix(n)
	}
	if n, ok := strings.CutPrefix(name, "delete-"); ok {
		// delete-TOKEN-N; a token may itself contain hyphens.
		return mode.IsDir() && len(n) > 23 && validToken(n[:22]) && n[22] == '-' && tempSuffix(n[23:])
	}
	n, ok := strings.CutPrefix(name, "compress-")
	return ok && mode.IsRegular() && tempSuffix(n)
}

// incomingLeftover is stagingLeftover for the spools and extractions of
// incoming/.
func incomingLeftover(name string, mode fs.FileMode) bool {
	if n, ok := strings.CutPrefix(name, "api-extract-"); ok {
		return mode.IsDir() && tempSuffix(n)
	}
	n, ok := strings.CutPrefix(name, "api-upload-")
	if rest, put := strings.CutPrefix(n, "put-"); put {
		n = rest
	} else {
		n = strings.TrimPrefix(n, "mcp-")
	}
	return ok && mode.IsRegular() && tempSuffix(n)
}

// tempSuffix is what os.CreateTemp and os.MkdirTemp append: a uint32 in decimal.
func tempSuffix(s string) bool {
	n, err := strconv.ParseUint(s, 10, 32)
	return err == nil && strconv.FormatUint(n, 10) == s
}
