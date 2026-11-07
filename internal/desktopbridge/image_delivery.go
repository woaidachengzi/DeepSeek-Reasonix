package desktopbridge

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// ValidateImageDelivery checks actual Markdown references, ignoring examples
// inside code fences. It uses precisely the preview path used by the client,
// including os.Root confinement and bounded raster/SVG decoding. It does not
// fetch remote URLs or guess whether prose ought to have included a chart.
func ValidateImageDelivery(ctx context.Context, workspace, answer string) error {
	if len(answer) > 2<<20 {
		return fmt.Errorf("answer exceeds image-reference validation limit")
	}
	source := []byte(answer)
	document := goldmark.DefaultParser().Parse(text.NewReader(source))
	seen := map[string]bool{}
	var failure error
	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		if err := ctx.Err(); err != nil {
			failure = err
			return ast.WalkStop, nil
		}
		var destination string
		originalLink := false
		switch n := node.(type) {
		case *ast.Image:
			destination = string(n.Destination)
		case *ast.Link:
			originalLink = true
			destination = string(n.Destination)
			ext := strings.ToLower(filepath.Ext(destination))
			if ext != ".svg" && ext != ".png" && ext != ".jpg" && ext != ".jpeg" && ext != ".gif" && ext != ".webp" {
				return ast.WalkContinue, nil
			}
		default:
			return ast.WalkContinue, nil
		}
		parsed, err := url.Parse(destination)
		if err == nil && (strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https") || (parsed.Scheme == "" && parsed.Host != "")) {
			return ast.WalkContinue, nil
		}
		key := fmt.Sprintf("%t:%s", originalLink, destination)
		if seen[key] {
			return ast.WalkContinue, nil
		}
		seen[key] = true
		if len(seen) > 16 {
			failure = fmt.Errorf("too many local image references; use at most 16 per answer")
			return ast.WalkStop, nil
		}
		if originalLink {
			// Original downloads can remain useful when SVG rasterization is absent.
			// Require an owned regular file, while preview images still require decode.
			path, err := workspaceImagePath(workspace, destination)
			if err == nil {
				var root *os.Root
				root, err = os.OpenRoot(workspace)
				if err == nil {
					info, statErr := root.Stat(path)
					root.Close()
					if statErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
						return ast.WalkContinue, nil
					}
				}
			}
			failure = fmt.Errorf("original image link %d does not name an owned regular file", len(seen))
			return ast.WalkStop, nil
		}
		view := readWorkspaceImage(workspace, destination)
		if view.ErrorCode != "" || view.URL == "" {
			// Avoid echoing an unbounded data URI or an authored path as instructions.
			failure = fmt.Errorf("local image reference %d cannot be previewed (%s)", len(seen), view.ErrorCode)
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	return failure
}
