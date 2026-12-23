package sync

import (
	"path/filepath"
	"strings"
	"testing"
)

// 外部連携 API の仕様書の形式（同じファイルに ?width= を付けたサムネイル）でも、元の画像と
// サムネイルが別のファイルになり、Windows で使えない ? が入らない（Issue #24）。
func TestResolveImageLocalPathKeepsQueryVariantsApart(t *testing.T) {
	m := &Manager{}
	base := filepath.Join("C:", "files")
	original := m.resolveImageLocalPath(base, "shops", "152", "/files/shop/152/photo1.png")
	w640 := m.resolveImageLocalPath(base, "shops", "152", "/files/shop/152/photo1.png?width=640")
	box := m.resolveImageLocalPath(base, "shops", "152", "https://example.com/files/shop/152/photo1.png?width=640&height=640&fit=bounds")
	noExt := m.resolveImageLocalPath(base, "events", "4750", "/files/eventnews/4750/photo1?width=640")

	if got, want := filepath.Base(original), "photo1.png"; got != want {
		t.Errorf("original = %q, want %q", got, want)
	}
	if got, want := filepath.Base(w640), "photo1_width-640.png"; got != want {
		t.Errorf("w640 = %q, want %q", got, want)
	}
	if got, want := filepath.Base(box), "photo1_width-640-height-640-fit-bounds.png"; got != want {
		t.Errorf("box = %q, want %q", got, want)
	}
	if got, want := filepath.Base(noExt), "photo1_width-640"; got != want {
		t.Errorf("noExt = %q, want %q", got, want)
	}
	for _, p := range []string{original, w640, box, noExt} {
		if strings.ContainsAny(filepath.Base(p), "?&=") {
			t.Errorf("unsafe file name: %q", p)
		}
	}
}

// クエリの無い今の形式（RCT GROUND・新 API の UUID のファイル名）は、今までと同じ場所のまま。
func TestResolveImageLocalPathUnchangedWithoutQuery(t *testing.T) {
	m := &Manager{}
	base := filepath.Join("C:", "files")
	got := m.resolveImageLocalPath(base, "shops", "S1", "/files/w640_bb5c44ff-db92-4c89-a15e-a1e0b63ecb6e.jpg")
	want := filepath.Join(base, "shops", "S1", "w640_bb5c44ff-db92-4c89-a15e-a1e0b63ecb6e.jpg")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
