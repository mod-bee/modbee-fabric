// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package ipc

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// endpoint is the socket in the data directory's run folder; where that path is too long for a Unix socket (a deep
// data directory), one in a folder of the system's temporary directory named for the data directory instead, so every
// process of one install still finds the others' and two installs never share one. Where that is too long as well (a
// deep TMPDIR), the folder is in /tmp.
func endpoint(dataDir, name string) string {
	ep := filepath.Join(dataDir, "run", name+".sock")
	if len(ep) <= maxSocketPath {
		return ep
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		abs = dataDir
	}
	sum := sha256.Sum256([]byte(abs))
	dir := "modbee-run-" + hex.EncodeToString(sum[:])[:12]
	if ep = filepath.Join(os.TempDir(), dir, name+".sock"); len(ep) <= maxSocketPath {
		return ep
	}
	return filepath.Join("/tmp", dir, name+".sock")
}

// maxSocketPath: a Unix socket's path is at most 107 bytes (sun_path is 108 with its NUL; 104 on macOS).
const maxSocketPath = 103

func listen(ep string) (net.Listener, error) {
	if len(ep) > maxSocketPath {
		return nil, fmt.Errorf("the data directory's path is too long for a Unix socket (%s is %d bytes, at most %d): use a shorter --data", ep, len(ep), maxSocketPath)
	}
	if err := os.MkdirAll(filepath.Dir(ep), 0o700); err != nil {
		return nil, err
	}
	// A folder in the shared temporary directory is this user's own, never one another user made first.
	if info, err := os.Lstat(filepath.Dir(ep)); err != nil {
		return nil, err
	} else if !ownFolder(info) {
		return nil, fmt.Errorf("%s is not a folder of this user's alone: remove it, or use a shorter --data", filepath.Dir(ep))
	}
	// A socket left by a process that was killed still exists as a file; nothing is listening on it.
	if err := os.Remove(ep); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", ep)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(ep, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func dial(ep string) (net.Conn, error) { return net.Dial("unix", ep) }

// ownFolder says whether a folder is a real one (not a link), this user's, that no one else may enter.
func ownFolder(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return info.IsDir() && info.Mode()&fs.ModeSymlink == 0 && info.Mode().Perm()&0o077 == 0 && (!ok || int(st.Uid) == os.Getuid())
}
