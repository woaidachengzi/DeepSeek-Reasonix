//go:build !darwin || !cgo

package imagepreview

// LocalSVGAvailable reports whether this build has an in-process native decoder.
func LocalSVGAvailable() bool { return false }

func renderLocalSVG([]byte, int, int) ([]byte, error) { return nil, errUnsupportedSVG }
