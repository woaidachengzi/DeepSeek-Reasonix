//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <CoreGraphics/CoreGraphics.h>
#include <stdlib.h>
#include <string.h>

int reasonix_static_svg_png(const void *source, size_t length, int width, int height,
                           void **output, size_t *output_length) {
    *output = NULL;
    *output_length = 0;
    if (!source || !length || width < 1 || height < 1 || width > 1200 || height > 1200) return 0;
    @autoreleasepool {
        CGColorSpaceRef color = NULL;
        CGContextRef context = NULL;
        CGImageRef rendered = NULL;
        @try {
            // All AppKit objects belong to this call's thread. No window or
            // main-runloop work is needed to draw the independent bitmap.
            NSData *data = [NSData dataWithBytes:source length:length];
            NSImage *image = [[NSImage alloc] initWithData:data];
            if (!image || !image.valid) return 0;
            NSRect rectangle = NSMakeRect(0, 0, width, height);
            CGImageRef native = [image CGImageForProposedRect:&rectangle context:nil hints:nil];
            if (!native) return 0;
            // Export into the named sRGB space rather than the machine's
            // current display profile, so previews have a stable destination.
            color = CGColorSpaceCreateWithName(kCGColorSpaceSRGB);
            if (!color) return 0;
            context = CGBitmapContextCreate(NULL, width, height, 8, (size_t)width * 4, color,
                                           kCGImageAlphaPremultipliedLast | kCGBitmapByteOrder32Big);
            if (!context) return 0;
            CGContextSetInterpolationQuality(context, kCGInterpolationHigh);
            CGContextDrawImage(context, CGRectMake(0, 0, width, height), native);
            rendered = CGBitmapContextCreateImage(context);
            if (!rendered) return 0;
            NSBitmapImageRep *bitmap = [[NSBitmapImageRep alloc] initWithCGImage:rendered];
            NSData *png = [bitmap representationUsingType:NSBitmapImageFileTypePNG properties:@{}];
            if (!png || png.length == 0 || png.length > (8u << 20)) return 0;
            void *bytes = malloc(png.length);
            if (!bytes) return 0;
            memcpy(bytes, png.bytes, png.length);
            *output = bytes;
            *output_length = png.length;
            return 1;
        } @catch (NSException *exception) {
            return 0;
        } @finally {
            if (rendered) CGImageRelease(rendered);
            if (context) CGContextRelease(context);
            if (color) CGColorSpaceRelease(color);
        }
    }
}
