package web

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

var indexAssetRefRE = regexp.MustCompile(`\b(?:src|href)=["'](/assets/[^"']+)["']`)

func TestDistFSContainsIndexAndReferencedAssets(t *testing.T) {
	dist := DistFS()

	indexBytes, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		t.Fatalf("read index.html from DistFS: %v", err)
	}
	if len(indexBytes) == 0 {
		t.Fatal("index.html in DistFS is empty")
	}

	matches := indexAssetRefRE.FindAllStringSubmatch(string(indexBytes), -1)
	if len(matches) == 0 {
		t.Fatal("index.html references no /assets/ script or stylesheet bundles")
	}

	var hasJS, hasCSS bool
	seen := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		ref := m[1]
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}

		rel := strings.TrimPrefix(ref, "/")
		data, err := fs.ReadFile(dist, rel)
		if err != nil {
			t.Errorf("referenced asset %q missing from DistFS: %v", ref, err)
			continue
		}
		if len(data) == 0 {
			t.Errorf("referenced asset %q in DistFS is empty", ref)
		}
		if strings.HasSuffix(rel, ".js") {
			hasJS = true
		}
		if strings.HasSuffix(rel, ".css") {
			hasCSS = true
		}
	}

	if !hasJS {
		t.Error("index.html does not reference any /assets/*.js bundle")
	}
	if !hasCSS {
		t.Error("index.html does not reference any /assets/*.css bundle")
	}
}
