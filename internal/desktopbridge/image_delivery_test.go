package desktopbridge

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestImageDeliveryValidatesRenderedReferences(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "chart.png"), imageFixture(t, 20, 10), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "broken.png"), []byte("not pixels"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "original.svg"), []byte(`<svg viewBox="0 0 2 2"></svg>`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		text  string
		valid bool
	}{
		{"![chart](chart.png)", true},
		{"![chart][image]\n\n[image]: chart.png", true},
		{"![chart](missing.png)", false},
		{"![chart](broken.png)", false},
		{"![chart](../outside.png)", false},
		{"![chart](https://example.invalid/chart.png)", true},
		{"```md\n![example](missing.png)\n```", true},
		{"`![example](missing.png)`", true},
		{"No usable data; preview unavailable.", true},
		{"[Original chart](missing.svg)", false},
		{"[Original chart](original.svg)", true},
		{"[Original](broken.png)\n\n![preview](broken.png)", false},
	} {
		if err := ValidateImageDelivery(t.Context(), root, tc.text); (err == nil) != tc.valid {
			t.Errorf("%q: %v", tc.text, err)
		}
	}
	outside := filepath.Join(t.TempDir(), "outside.png")
	if err := os.WriteFile(outside, imageFixture(t, 2, 2), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape.png")); err == nil {
		if ValidateImageDelivery(t.Context(), root, "![chart](escape.png)") == nil {
			t.Fatal("symlink escaped workspace")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ValidateImageDelivery(ctx, root, "![chart](chart.png)") == nil {
		t.Fatal("ignored cancellation")
	}
}
