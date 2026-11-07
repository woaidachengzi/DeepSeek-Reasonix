package builtin

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reasonix/internal/imagepreview"
	"reasonix/internal/tool"
	"strings"
	"testing"
)

func TestViewImageUsesNativeLocalSVGPreview(t *testing.T) {
	dir := t.TempDir()
	const chart = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 640 320"><rect width="640" height="320" fill="white"/><polyline points="20,280 200,100 400,180 620,40" fill="none" stroke="#2563c8" stroke-width="3"/></svg>`
	if err := os.WriteFile(filepath.Join(dir, "chart.svg"), []byte(chart), 0600); err != nil {
		t.Fatal(err)
	}
	reader := viewImage{workDir: dir}
	out, images, err := reader.ExecuteWithImages(context.Background(), argsJSON(t, map[string]any{"path": "chart.svg"}))
	if !imagepreview.LocalSVGAvailable() {
		if err == nil || len(images) != 0 {
			t.Fatal("SVG returned without a supported native renderer")
		}
		return
	}
	if err != nil || !strings.Contains(out, "640x320") || len(images) != 1 || !strings.HasPrefix(images[0], "data:image/png;base64,") {
		t.Fatalf("unexpected SVG inspection result: %s %v", out, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "unsafe.svg"), []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 20" onload="alert(1)"><rect width="20" height="20"/></svg>`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, images, err := reader.ExecuteWithImages(context.Background(), argsJSON(t, map[string]any{"path": "unsafe.svg"})); err == nil || len(images) != 0 {
		t.Fatal("active SVG was admitted for model inspection")
	}
}

func TestViewImageWorkspaceAndConfinement(t *testing.T) {
	dir := t.TempDir()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "picture.bin")
	if err := os.WriteFile(path, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	ts := (Workspace{Dir: dir}).Tools("view_image")
	if len(ts) != 1 {
		t.Fatalf("tools: %v", ts)
	}
	out, images, err := ts[0].(tool.ImageTool).ExecuteWithImages(context.Background(), argsJSON(t, map[string]any{"path": "picture.bin"}))
	if err != nil || !strings.Contains(out, "2x3") || len(images) != 1 || images[0] != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(b.Bytes()) {
		t.Fatalf("output=%s images=%v err=%v", out, images, err)
	}
	alias := filepath.Join(t.TempDir(), "alias.png")
	if err := os.Symlink(path, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, p := range []string{path, alias} {
		_, images, err := (viewImage{forbidRoots: realRoots([]string{dir})}).ExecuteWithImages(context.Background(), argsJSON(t, map[string]any{"path": p}))
		if err == nil || len(images) != 0 {
			t.Fatalf("forbidden image read: %s", p)
		}
	}
}

func TestViewImageRejectsInvalidInputs(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string][]byte{"text.png": []byte("not an image"), "large.png": make([]byte, viewImageMaxBytes+1)} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
		_, images, err := (viewImage{}).ExecuteWithImages(context.Background(), argsJSON(t, map[string]any{"path": p}))
		if err == nil || len(images) != 0 {
			t.Fatalf("accepted %s", name)
		}
	}
	for _, p := range []string{"", dir, filepath.Join(dir, "missing")} {
		_, _, err := (viewImage{}).ExecuteWithImages(context.Background(), argsJSON(t, map[string]any{"path": p}))
		if err == nil {
			t.Fatalf("accepted %q", p)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := (viewImage{}).ExecuteWithImages(ctx, argsJSON(t, map[string]any{"path": "x"})); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v", err)
	}
}

func TestViewImageExternalAlias(t *testing.T) {
	external := t.TempDir()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(external, "x.png"), b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	resolver := NewPathResolver()
	token := "__reasonix_external_folder/test/Images"
	resolver.RegisterReadRoot(token, external)
	ts := (Workspace{Dir: t.TempDir(), ReadPaths: resolver}).Tools("view_image")
	for _, name := range []string{"x.png", "missing.png"} {
		out, _, err := ts[0].(tool.ImageTool).ExecuteWithImages(context.Background(), argsJSON(t, map[string]any{"path": token + "/" + name}))
		if name == "x.png" && err != nil {
			t.Fatal(err)
		}
		if err != nil {
			out += err.Error()
		}
		if strings.Contains(out, external) || !strings.Contains(out, token) {
			t.Fatalf("alias not preserved: %s", out)
		}
	}
}
