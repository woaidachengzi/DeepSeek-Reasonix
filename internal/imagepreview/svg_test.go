package imagepreview

import (
	"bytes"
	"encoding/xml"
	"image/color"
	"image/png"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestStaticSVGRebuildsStyleAndPreservesViewBox(t *testing.T) {
	source := []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" width="100%" viewBox="-10 -20 680 452" style="background:#fff"><g style="stroke:var(--color-border-primary);fill:none"><polyline points="0,10 20,12 30,8"/><text x="10" y="20" style="fill:var(--color-text-primary);font-size:12">BOLL &amp; gold</text></g></svg>`)
	// A CSS background is outside the SVG drawing subset. Use an actual rect
	// so the preview and source retain the same drawing semantics.
	if _, _, _, err := sanitizeSVG(source); err == nil {
		t.Fatal("CSS background accepted")
	}
	source = bytes.Replace(source, []byte(` style="background:#fff"`), nil, 1)
	clean, width, height, err := sanitizeSVG(source)
	if err != nil || width != 680 || height != 452 {
		t.Fatalf("viewport: %dx%d, %v", width, height, err)
	}
	for _, forbidden := range []string{"style=", "var(", "<?"} {
		if bytes.Contains(clean, []byte(forbidden)) {
			t.Fatalf("source syntax survived rebuilding: %s", forbidden)
		}
	}
	for _, expected := range []string{`viewBox="-10 -20 680 452"`, `width="680"`, `height="452"`, `stroke="#a6adb8"`, `fill="#1f2937"`, "BOLL &amp; gold"} {
		if !bytes.Contains(clean, []byte(expected)) {
			t.Fatalf("missing reconstructed field %q: %s", expected, clean)
		}
	}
	if err := xml.Unmarshal(clean, new(any)); err != nil {
		t.Fatalf("rebuilt SVG is not XML: %v", err)
	}
}

func TestStaticSVGRejectsActiveContentAndInvalidGeometry(t *testing.T) {
	for name, body := range map[string]string{
		"script":        `<script>alert(1)</script>`,
		"event":         `<rect onload="alert(1)"/>`,
		"foreignObject": `<foreignObject><div/></foreignObject>`,
		"image":         `<image href="file:///secret"/>`,
		"use":           `<use href="#shape"/>`,
		"filter":        `<filter id="blur"><feGaussianBlur stdDeviation="3"/></filter>`,
		"style block":   `<style>@import 'https://example.invalid/';</style>`,
		"url":           `<rect fill="url(https://example.invalid/a)"/>`,
		"fragment url":  `<rect fill="url(#paint)"/>`,
		"href":          `<g href="https://example.invalid/"/>`,
		"namespace":     `<a:rect xmlns:a="https://example.invalid/"/>`,
		"xml base":      `<g xml:base="https://example.invalid/"/>`,
		"CSS escape":    `<rect style="fill:u\72l(https://example.invalid/a)"/>`,
		"invalid CSS":   `<rect style="fill:#fff; filter:blur(5px)"/>`,
		"NaN":           `<path d="M0 NaN L10 20"/>`,
		"infinity":      `<path d="M0 1e9999"/>`,
		"font budget":   `<text font-size="1000000">x</text>`,
		"percent font":  `<g font-size="1000%"><g font-size="1000%"><text>x</text></g></g>`,
		"duplicate":     `<rect fill="#fff" fill="#000"/>`,
		"path syntax":   `<path d="M0 0 javascript:alert(1)"/>`,
		"scaling":       `<g transform="scale(1000000)"><text>x</text></g>`,
		"skew":          `<g transform="skewX(90)"><text>x</text></g>`,
		"mixed units":   `<rect width="20px%"/>`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, _, err := sanitizeSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 680 452">` + body + `</svg>`)); err == nil {
				t.Fatal("active or invalid SVG accepted")
			}
		})
	}
	for name, source := range map[string]string{
		"doctype":        `<!DOCTYPE svg [<!ENTITY x SYSTEM "file:///secret">]><svg viewBox="0 0 10 10">&x;</svg>`,
		"PI":             `<?xml-stylesheet href="file:///secret"?><svg viewBox="0 0 10 10"/>`,
		"namespace":      `<svg xmlns="https://example.invalid/" viewBox="0 0 10 10"/>`,
		"multiple roots": `<svg viewBox="0 0 10 10"/><svg viewBox="0 0 10 10"/>`,
		"nested SVG":     `<svg viewBox="0 0 10 10"><svg viewBox="0 0 10 10"/></svg>`,
		"negative":       `<svg viewBox="0 0 -10 10"/>`,
		"oversized":      `<svg width="10000" height="10000" viewBox="0 0 10 10"/>`,
		"partial size":   `<svg width="40000000" viewBox="0 0 10 10"/>`,
		"negative size":  `<svg width="-1" viewBox="0 0 10 10"/>`,
		"missing size":   `<svg/>`,
		"subnormal":      `<svg viewBox="0 0 1e-320 1e-320"/>`,
		"extreme ratio":  `<svg viewBox="0 0 100 1e-300"/>`,
		"deep":           `<svg viewBox="0 0 10 10">` + strings.Repeat(`<g>`, svgMaxDepth) + strings.Repeat(`</g>`, svgMaxDepth) + `</svg>`,
		"nodes":          `<svg viewBox="0 0 10 10">` + strings.Repeat(`<rect/>`, svgMaxNodes) + `</svg>`,
		"numbers":        `<svg viewBox="0 0 10 10"><polyline points="` + strings.Repeat(`0 `, svgMaxNumbers+1) + `"/></svg>`,
		"bytes":          `<svg viewBox="0 0 10 10"><desc>` + strings.Repeat(`x`, svgMaxBytes) + `</desc></svg>`,
		"text budget":    `<svg viewBox="0 0 10 10"><text>` + strings.Repeat(`x`, svgMaxText+1) + `</text></svg>`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, _, err := sanitizeSVG([]byte(source)); err == nil {
				t.Fatal("unsafe or oversized SVG accepted")
			}
		})
	}
}

func TestStaticSVGPreservesAbsoluteViewportAndAspectMode(t *testing.T) {
	clean, width, height, err := sanitizeSVG([]byte(`<svg width="200" height="100" viewBox="0 0 100 100" preserveAspectRatio="none"><circle cx="50" cy="50" r="20"/></svg>`))
	if err != nil || width != 200 || height != 100 || !bytes.Contains(clean, []byte(`preserveAspectRatio="none"`)) {
		t.Fatalf("absolute viewport changed: %dx%d %s %v", width, height, clean, err)
	}
}

func TestLocalSVGNativePNGHasBoundedPixelsAndAspectRatio(t *testing.T) {
	source := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="100%" viewBox="-10 -20 2400 1200"><rect x="-10" y="-20" width="1200" height="600" fill="#ff0000"/><rect x="1190" y="-20" width="1200" height="600" fill="#0000ff"/><rect x="-10" y="580" width="1200" height="600" fill="#00ff00"/><rect x="1190" y="580" width="1200" height="600" fill="#ffff00"/></svg>`)
	preview, err := LocalSVG(source)
	if !LocalSVGAvailable() {
		if err == nil || preview != nil {
			t.Fatal("native SVG preview accepted on unsupported build")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	image, err := png.Decode(bytes.NewReader(preview))
	if err != nil || image.Bounds().Dx() != 1200 || image.Bounds().Dy() != 600 {
		t.Fatalf("bounded native PNG: %v, %v", image, err)
	}
	for _, sample := range []struct {
		x, y int
		want color.NRGBA
	}{
		{100, 100, color.NRGBA{R: 255, A: 255}},
		{1100, 100, color.NRGBA{B: 255, A: 255}},
		{100, 500, color.NRGBA{G: 255, A: 255}},
		{1100, 500, color.NRGBA{R: 255, G: 255, A: 255}},
	} {
		got := color.NRGBAModel.Convert(image.At(sample.x, sample.y)).(color.NRGBA)
		if !svgPixelMatches(got, sample.want) {
			t.Fatalf("native drawing lost colors, orientation, or viewBox origin at %d,%d: %v", sample.x, sample.y, got)
		}
	}
}

func TestLocalSVGConcurrentNativePreviews(t *testing.T) {
	if !LocalSVGAvailable() {
		t.Skip("native renderer unavailable")
	}
	var group sync.WaitGroup
	for _, expected := range []color.NRGBA{
		{R: 255, A: 255}, {G: 255, A: 255}, {B: 255, A: 255}, {R: 255, B: 255, A: 255},
	} {
		group.Go(func() {
			fill := "rgb(" + strconv.Itoa(int(expected.R)) + "," + strconv.Itoa(int(expected.G)) + "," + strconv.Itoa(int(expected.B)) + ")"
			preview, err := LocalSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 32"><rect width="64" height="32" fill="` + fill + `"/></svg>`))
			if err != nil {
				t.Error(err)
				return
			}
			image, err := png.Decode(bytes.NewReader(preview))
			if err != nil || image.Bounds().Dx() != 64 || image.Bounds().Dy() != 32 {
				t.Errorf("concurrent native preview: %v", err)
				return
			}
			if got := color.NRGBAModel.Convert(image.At(30, 15)).(color.NRGBA); !svgPixelMatches(got, expected) {
				t.Errorf("native preview shared pixels across calls: got %v, want %v", got, expected)
			}
		})
	}
	group.Wait()
}

func TestLocalSVGNativeKeepsExplicitAspectMode(t *testing.T) {
	if !LocalSVGAvailable() {
		t.Skip("native renderer unavailable")
	}
	preview, err := LocalSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="200" height="100" viewBox="0 0 100 100" preserveAspectRatio="none"><rect width="100" height="100" fill="#fff"/><circle cx="50" cy="50" r="20" fill="#f00"/></svg>`))
	if err != nil {
		t.Fatal(err)
	}
	image, err := png.Decode(bytes.NewReader(preview))
	if err != nil || image.Bounds().Dx() != 200 || image.Bounds().Dy() != 100 {
		t.Fatalf("explicit viewport changed: %v", err)
	}
	wide := color.NRGBAModel.Convert(image.At(135, 50)).(color.NRGBA)
	below := color.NRGBAModel.Convert(image.At(100, 75)).(color.NRGBA)
	if !svgPixelMatches(wide, color.NRGBA{R: 255, A: 255}) || !svgPixelMatches(below, color.NRGBA{R: 255, G: 255, B: 255, A: 255}) {
		t.Fatalf("explicit aspect mode changed: wide %v, below %v", wide, below)
	}
}

func svgPixelMatches(got, want color.NRGBA) bool {
	if got.A != want.A {
		return false
	}
	// AppKit's source-to-sRGB conversion can round 8-bit channels by 1–2 LSB.
	// The sample coordinates and alpha remain exact, preserving the geometry,
	// orientation, and cross-call pixel ownership assertions above.
	for _, pair := range [][2]uint8{{got.R, want.R}, {got.G, want.G}, {got.B, want.B}} {
		delta := int(pair[0]) - int(pair[1])
		if delta < -2 || delta > 2 {
			return false
		}
	}
	return true
}
