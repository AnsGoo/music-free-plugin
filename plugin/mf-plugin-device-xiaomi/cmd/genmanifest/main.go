// Command genmanifest writes the manifest.json for a multi-arch plugin bundle.
//
// The platform map is derived from the build matrix in build.sh, so the
// manifest can never drift from the binaries actually present in the zip. The
// checked-in manifest keeps entry.cmd for "build from source and point the
// host at this directory" development; a bundle replaces that with the map.
//
// Usage (from the plugin module root):
//
//	go run ./cmd/genmanifest -in manifest.json -out dist/xiaomi/manifest.json \
//	    -platforms linux/amd64,linux/arm64 -binary deviceplugin-xiaomi
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
)

func main() {
	src := flag.String("in", "manifest.json", "source manifest to copy fields from")
	out := flag.String("out", "", "where to write the packaged manifest")
	list := flag.String("platforms", "", "comma-separated <goos>/<goarch> list")
	binary := flag.String("binary", "", "executable file name inside bin/<platform>/")
	flag.Parse()

	if *out == "" || *binary == "" || strings.TrimSpace(*list) == "" {
		fmt.Fprintln(os.Stderr, "genmanifest: -out, -platforms and -binary are required")
		os.Exit(2)
	}

	raw, err := os.ReadFile(*src)
	if err != nil {
		fmt.Fprintf(os.Stderr, "genmanifest: %v\n", err)
		os.Exit(1)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		fmt.Fprintf(os.Stderr, "genmanifest: parse %s: %v\n", *src, err)
		os.Exit(1)
	}
	entry, ok := doc["entry"].(map[string]any)
	if !ok {
		fmt.Fprintf(os.Stderr, "genmanifest: %s has no entry object\n", *src)
		os.Exit(1)
	}

	platforms := make(map[string]string)
	for _, item := range strings.Split(*list, ",") {
		p := strings.TrimSpace(item)
		if p == "" {
			continue
		}
		if strings.Count(p, "/") != 1 {
			fmt.Fprintf(os.Stderr, "genmanifest: invalid platform %q (want <goos>/<goarch>)\n", p)
			os.Exit(2)
		}
		platforms[p] = "bin/" + p + "/" + *binary
	}
	if len(platforms) == 0 {
		fmt.Fprintln(os.Stderr, "genmanifest: platform list is empty")
		os.Exit(2)
	}
	entry["platforms"] = platforms
	// A bundle is platform-addressed; keeping cmd would let a host ignore the
	// map and try to exec a file that does not exist next to the manifest.
	delete(entry, "cmd")

	buf, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "genmanifest: encode: %v\n", err)
		os.Exit(1)
	}
	buf = append(buf, '\n')
	if err := os.WriteFile(*out, buf, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "genmanifest: %v\n", err)
		os.Exit(1)
	}

	keys := make([]string, 0, len(platforms))
	for k := range platforms {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Printf("manifest: %s (%s)\n", *out, strings.Join(keys, ", "))
}
