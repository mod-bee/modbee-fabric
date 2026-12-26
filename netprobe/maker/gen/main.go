// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// gen makes makers.gz from the npm package oui-data, whose version and checksum are pinned here: one line for each maker,
// its name, then the parts of the hardware addresses it was given. Run it by `go generate ./netprobe/maker`.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
)

const (
	version = "2.1.89"
	sum     = "OklxMJ2UfB4NFnJo/fFMxPKygJDxN2WACfkx585YxxdEM0WRvoxy9BUnBPj5nJ4jaGmc6zvYlRODKoERQaK/NA=="
	from    = "https://registry.npmjs.org/oui-data/-/oui-data-" + version + ".tgz"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	r, err := http.Get(from)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if h := sha512.Sum512(b); base64.StdEncoding.EncodeToString(h[:]) != sum {
		return fmt.Errorf("%s (HTTP %d) is not the file it was", from, r.StatusCode)
	}
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return err
	}
	var all map[string]string
	for t := tar.NewReader(z); ; {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		switch h.Name {
		case "package/index.json":
			if err := json.NewDecoder(t).Decode(&all); err != nil {
				return err
			}
		case "package/LICENSE":
			text, err := io.ReadAll(t)
			if err != nil {
				return err
			}
			if err := os.WriteFile("LICENSE-oui-data", text, 0o644); err != nil {
				return err
			}
		}
	}
	return write(all)
}

func write(all map[string]string) error {
	parts := map[string][]string{}
	for part, who := range all {
		// The first line is the name, the address of its office follows.
		name, _, _ := strings.Cut(who, "\n")
		if name = strings.Join(strings.Fields(name), " "); name == "" || strings.EqualFold(name, "private") || name == "IEEE Registration Authority" {
			continue
		}
		parts[name] = append(parts[name], strings.ToUpper(part))
	}
	names := make([]string, 0, len(parts))
	for name := range parts {
		names = append(names, name)
	}
	slices.Sort(names)
	var out bytes.Buffer
	w, _ := gzip.NewWriterLevel(&out, gzip.BestCompression)
	for _, name := range names {
		slices.Sort(parts[name])
		fmt.Fprintf(w, "%s\t%s\n", name, strings.Join(parts[name], " "))
	}
	if err := w.Close(); err != nil {
		return err
	}
	return os.WriteFile("makers.gz", out.Bytes(), 0o644)
}
