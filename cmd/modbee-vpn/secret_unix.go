// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build !windows

package main

import (
	"errors"
	"io"
	"os"
	"strconv"
	"syscall"
)

func writeSecret(file string, secret []byte) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(secret)
	return errors.Join(err, f.Close())
}

// readSecret reads the file the client wrote. It must be a plain file nobody but its owner can read, and its owner the
// person who asked for the rights where the system says who that is (pkexec). The client removes it: this process, with
// its rights, deletes nothing by a name somebody else chose.
func readSecret(file string) ([]byte, error) {
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	i, err := f.Stat()
	if err != nil {
		return nil, err
	}
	bad := errors.New("the file with the secret is not one modbee-vpn client made")
	if !i.Mode().IsRegular() || i.Mode().Perm()&0o077 != 0 || i.Size() != secretBytes {
		return nil, bad
	}
	if asked := os.Getenv("PKEXEC_UID"); asked != "" {
		st, ok := i.Sys().(*syscall.Stat_t)
		if !ok || strconv.FormatUint(uint64(st.Uid), 10) != asked {
			return nil, bad
		}
	}
	b := make([]byte, secretBytes)
	_, err = io.ReadFull(f, b)
	return b, err
}
