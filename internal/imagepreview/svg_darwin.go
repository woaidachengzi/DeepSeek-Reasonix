//go:build darwin && cgo

package imagepreview

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Foundation -framework AppKit -framework CoreGraphics
#include <stdlib.h>
int reasonix_static_svg_png(const void *source, size_t length, int width, int height, void **output, size_t *output_length);
*/
import "C"

import "unsafe"

// LocalSVGAvailable reports whether this build has an in-process native decoder.
func LocalSVGAvailable() bool { return true }

func renderLocalSVG(source []byte, width, height int) ([]byte, error) {
	if len(source) == 0 || width < 1 || height < 1 || width > svgPreviewSide || height > svgPreviewSide {
		return nil, errUnsupportedSVG
	}
	var output unsafe.Pointer
	var length C.size_t
	ok := C.reasonix_static_svg_png(unsafe.Pointer(&source[0]), C.size_t(len(source)), C.int(width), C.int(height), &output, &length)
	defer C.free(output)
	if ok == 0 || output == nil || length == 0 || length > 8<<20 {
		return nil, errUnsupportedSVG
	}
	return C.GoBytes(output, C.int(length)), nil
}
