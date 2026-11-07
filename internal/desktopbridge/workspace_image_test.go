package desktopbridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"reasonix/internal/imagepreview"
)

func imageFixture(t *testing.T, width, height int) []byte {
	t.Helper()
	pixels := image.NewNRGBA(image.Rect(0, 0, width, height))
	pixels.Set(0, 0, color.NRGBA{R: 255, A: 255})
	var data bytes.Buffer
	if err := png.Encode(&data, pixels); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestWorkspaceImageLocalSVGPreviewRetainsOwnedRasterBoundary(t *testing.T) {
	root := t.TempDir()
	data := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="100%" viewBox="0 0 2400 1200"><rect width="2400" height="1200" fill="white"/><path d="M 20 900 L 1000 200 L 2300 700" fill="none" stroke="#2563c8" stroke-width="8"/><text x="40" y="60" font-size="36">Chart preview</text></svg>`)
	path := filepath.Join(root, "chart.svg")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"chart.svg", path, "file://" + filepath.ToSlash(path)} {
		view := readWorkspaceImage(root, source)
		if !imagepreview.LocalSVGAvailable() {
			if view.URL != "" || view.ErrorCode != "unsupported-type" {
				t.Fatal("SVG returned without a native renderer")
			}
			continue
		}
		if view.ErrorCode != "" || view.Filename != "chart.svg" || view.Mime != "image/png" || view.Size != int64(len(data)) {
			t.Fatalf("unexpected local preview metadata: %+v", view)
		}
		payload, ok := strings.CutPrefix(view.URL, "data:image/png;base64,")
		if !ok {
			t.Fatal("local SVG was not rasterized")
		}
		pixels, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			t.Fatal(err)
		}
		size, _, err := image.DecodeConfig(bytes.NewReader(pixels))
		if err != nil || size.Width != 1200 || size.Height != 600 {
			t.Fatalf("preview lost its bounds or aspect ratio: %+v %v", size, err)
		}
	}
	if got := workspaceImagePixels(data, "chart.svg", int64(len(data)), ""); got.URL != "" || got.ErrorCode != "unsupported-type" {
		t.Fatal("shared raster decoder admitted raw SVG")
	}
	if got := readWorkspaceImage(root, "data:image/svg+xml;base64,"+base64.StdEncoding.EncodeToString(data)); got.URL != "" {
		t.Fatal("inline SVG bypassed the owned-file requirement")
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "chart.svg"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if got := readWorkspaceImage(root, "escape/chart.svg"); got.URL != "" || got.ErrorCode == "" {
		t.Fatal("SVG preview escaped its owned workspace")
	}
}

func TestWorkspaceImageUsesOwnedRootAndBoundedRasterPixels(t *testing.T) {
	root := t.TempDir()
	data := imageFixture(t, 2400, 1200)
	path := filepath.Join(root, "screen shot.png")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"screen%20shot.png", path, "file://" + filepath.ToSlash(path)} {
		view := readWorkspaceImage(root, source)
		if view.ErrorCode != "" || view.Size != int64(len(data)) || view.Mime != "image/png" {
			t.Fatalf("view: %+v", view)
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(view.URL, "data:image/png;base64,"))
		if err != nil {
			t.Fatal(err)
		}
		cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil || cfg.Width != 1200 || cfg.Height != 600 {
			t.Fatalf("bounded config: %+v %v", cfg, err)
		}
	}
	outside := t.TempDir()
	outsidePath := filepath.Join(outside, "outside.png")
	if err := os.WriteFile(outsidePath, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{outsidePath, "../outside.png", "%2e%2e/outside.png", "escape/outside.png", "file://foreign/screen.png", "https://example.org/image.png", "javascript:alert(1)", "screen%00shot.png", "screen%20shot.png?key=secret"} {
		if view := readWorkspaceImage(root, source); view.URL != "" || view.ErrorCode == "" {
			t.Fatalf("unsafe source authorized: %q", source)
		}
	}
	for _, pair := range []struct {
		name string
		data []byte
	}{{"secret.png", []byte("not-image-secret")}, {"script.svg", []byte(`<svg onload="alert(1)"/>`)}} {
		if err := os.WriteFile(filepath.Join(root, pair.name), pair.data, 0600); err != nil {
			t.Fatal(err)
		}
		if view := readWorkspaceImage(root, pair.name); view.URL != "" {
			t.Fatal("non-raster returned")
		}
	}
	if view := readWorkspaceImage(root, "."); view.ErrorCode != "forbidden" {
		t.Fatalf("directory: %+v", view)
	}
}

func TestWorkspaceImageRejectsBytePixelAndInlineFormatSpoofing(t *testing.T) {
	root := t.TempDir()
	f, err := os.Create(filepath.Join(root, "large.png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(workspaceImageMaxBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if got := readWorkspaceImage(root, "large.png").ErrorCode; got != "too-large" {
		t.Fatal(got)
	}
	data := imageFixture(t, 1, 1)
	oversized := append([]byte(nil), data...)
	binary.BigEndian.PutUint32(oversized[16:20], 100000)
	binary.BigEndian.PutUint32(oversized[20:24], 100000)
	binary.BigEndian.PutUint32(oversized[29:33], crc32.ChecksumIEEE(oversized[12:29]))
	if view := workspaceImagePixels(oversized, "bomb.png", int64(len(oversized)), ""); view.ErrorCode != "too-large" {
		t.Fatal(view.ErrorCode)
	}
	inline := base64.StdEncoding.EncodeToString(data)
	if view := readWorkspaceImage(root, "data:image/png;base64,"+inline); view.ErrorCode != "" || view.URL == "" {
		t.Fatal(view.ErrorCode)
	}
	if view := readWorkspaceImage(root, "data:image/jpeg;base64,"+inline); view.ErrorCode != "invalid-image" {
		t.Fatal(view.ErrorCode)
	}
	if view := readWorkspaceImage(root, "data:image/svg+xml;base64,"+inline); view.URL != "" {
		t.Fatal("inline SVG authorized")
	}
}

func TestWorkspaceImageRejectsOtherSessionAndClosedRuntime(t *testing.T) {
	runtime := &workspaceRuntime{fakeRuntime: &fakeRuntime{path: "/session", state: "idle"}, root: t.TempDir()}
	manager := NewRuntimeManager(RuntimeFactoryFunc(func(context.Context, OpenRequest) (Runtime, error) { return runtime, nil }))
	if _, err := manager.Open(context.Background(), OpenRequest{SessionID: "owned"}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.WorkspaceImage("other", "a.png"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatal(err)
	}
	if _, err := manager.WorkspaceImage("owned", "missing.png"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.WorkspaceImage("owned", "a.png"); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestWorkspaceImageHeldRootAliasesAndNilRoot(t *testing.T) {
	base := t.TempDir()
	data := imageFixture(t, 1, 1)
	if err := os.WriteFile(filepath.Join(base, "owned.png"), data, 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(base, alias); err != nil {
		t.Fatal(err)
	}
	if v := ReadWorkspaceImageFromRoot(root, filepath.Join(alias, "owned.png"), alias); v.ErrorCode != "" {
		t.Fatal("same inode alias rejected", v.ErrorCode)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "owned.png"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if v := ReadWorkspaceImageFromRoot(root, filepath.Join(outside, "owned.png"), outside); v.URL != "" || v.ErrorCode != "forbidden" {
		t.Fatal("alternate prefix became a filesystem grant")
	}
	if v := ReadWorkspaceImageFromRoot(nil, "owned.png", base); v.URL != "" || v.ErrorCode != "forbidden" {
		t.Fatal("nil root read a file")
	}
	if v := ReadWorkspaceImageFromRoot(nil, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(data)); v.ErrorCode != "" {
		t.Fatal("inline raster needs filesystem authority")
	}
	if err := os.Rename(base, base+"-held"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Remove(filepath.Join(base, "owned.png"))
		_ = os.Remove(base)
		_ = os.Rename(base+"-held", base)
	})
	if err := os.Mkdir(base, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "owned.png"), imageFixture(t, 2, 1), 0600); err != nil {
		t.Fatal(err)
	}
	v := ReadWorkspaceImageFromRoot(root, "owned.png")
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(v.URL, "data:image/png;base64,"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width != 1 {
		t.Fatal("held root followed a replacement pathname")
	}
}
