// Package imagepreview converts a bounded subset of static SVG into raster previews.
package imagepreview

import (
	"bytes"
	"encoding/xml"
	"errors"
	"image/png"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	svgMaxBytes    = 1 << 20
	svgMaxNodes    = 12000
	svgMaxDepth    = 32
	svgMaxNumbers  = 120000
	svgMaxText     = 64 << 10
	svgMaxPixels   = 40_000_000
	svgPreviewSide = 1200
)

var errUnsupportedSVG = errors.New("unsupported static SVG preview")

var svgNumber = regexp.MustCompile(`^[+-]?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?`)
var svgHexColor = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
var svgNamedColor = regexp.MustCompile(`^[a-zA-Z]{1,24}$`)
var svgFunctionColor = regexp.MustCompile(`^(?:rgb|rgba|hsl|hsla)\([0-9+.,% /-]{1,100}\)$`)
var svgFontFamily = regexp.MustCompile(`^[\pL\pN .,'_-]{1,200}$`)

var svgElements = map[string]bool{
	"svg": true, "g": true, "path": true, "polyline": true, "polygon": true,
	"line": true, "rect": true, "circle": true, "ellipse": true,
	"text": true, "tspan": true, "title": true, "desc": true,
}

var svgNumberAttributes = map[string]bool{
	"x": true, "y": true, "x1": true, "y1": true, "x2": true, "y2": true,
	"cx": true, "cy": true, "r": true, "rx": true, "ry": true,
	"width": true, "height": true, "dx": true, "dy": true,
	"stroke-width": true, "stroke-miterlimit": true, "stroke-dashoffset": true,
	"opacity": true, "fill-opacity": true, "stroke-opacity": true, "font-size": true,
}

var svgThemeColors = map[string]string{
	"--color-border-tertiary":    "#e2e6ec",
	"--color-border-primary":     "#a6adb8",
	"--color-border-secondary":   "#d2d7df",
	"--color-text-tertiary":      "#8a919d",
	"--color-text-primary":       "#1f2937",
	"--color-text-secondary":     "#667085",
	"--color-background-primary": "#ffffff",
}

// LocalSVG returns only PNG bytes. Source SVG is parsed and rebuilt before the
// platform decoder sees it, and the caller retains workspace/session ownership.
func LocalSVG(data []byte) ([]byte, error) {
	if !LocalSVGAvailable() {
		return nil, errUnsupportedSVG
	}
	source, width, height, err := sanitizeSVG(data)
	if err != nil {
		return nil, err
	}
	preview, err := renderLocalSVG(source, width, height)
	if err != nil || len(preview) == 0 || len(preview) > 8<<20 {
		return nil, errUnsupportedSVG
	}
	config, err := png.DecodeConfig(bytes.NewReader(preview))
	if err != nil || config.Width != width || config.Height != height {
		return nil, errUnsupportedSVG
	}
	return preview, nil
}

func sanitizeSVG(data []byte) ([]byte, int, int, error) {
	if len(data) == 0 || len(data) > svgMaxBytes {
		return nil, 0, 0, errUnsupportedSVG
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var output bytes.Buffer
	encoder := xml.NewEncoder(&output)
	var stack []string
	nodes, numbers, textBytes, width, height := 0, 0, 0, 0, 0
	rootClosed := false
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, 0, 0, errUnsupportedSVG
		}
		switch token := token.(type) {
		case xml.StartElement:
			nodes++
			if rootClosed || nodes > svgMaxNodes || len(stack) >= svgMaxDepth || !svgElements[token.Name.Local] ||
				(token.Name.Space != "" && token.Name.Space != "http://www.w3.org/2000/svg") ||
				(len(stack) == 0 && token.Name.Local != "svg") || (len(stack) > 0 && token.Name.Local == "svg") {
				return nil, 0, 0, errUnsupportedSVG
			}
			attributes, err := svgAttributes(token.Attr, &numbers)
			if err != nil {
				return nil, 0, 0, err
			}
			if len(stack) == 0 {
				width, height, err = svgViewport(attributes)
				if err != nil {
					return nil, 0, 0, err
				}
				attributes["xmlns"] = "http://www.w3.org/2000/svg"
			}
			keys := make([]string, 0, len(attributes))
			for key := range attributes {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			clean := xml.StartElement{Name: xml.Name{Local: token.Name.Local}}
			for _, key := range keys {
				clean.Attr = append(clean.Attr, xml.Attr{Name: xml.Name{Local: key}, Value: attributes[key]})
			}
			if err := encoder.EncodeToken(clean); err != nil {
				return nil, 0, 0, errUnsupportedSVG
			}
			stack = append(stack, token.Name.Local)
		case xml.EndElement:
			if len(stack) == 0 || stack[len(stack)-1] != token.Name.Local {
				return nil, 0, 0, errUnsupportedSVG
			}
			if err := encoder.EncodeToken(xml.EndElement{Name: xml.Name{Local: token.Name.Local}}); err != nil {
				return nil, 0, 0, errUnsupportedSVG
			}
			stack = stack[:len(stack)-1]
			rootClosed = len(stack) == 0
		case xml.CharData:
			if len(stack) == 0 {
				if strings.TrimSpace(string(token)) != "" {
					return nil, 0, 0, errUnsupportedSVG
				}
				continue
			}
			textBytes += len(strings.TrimSpace(string(token)))
			if textBytes > svgMaxText {
				return nil, 0, 0, errUnsupportedSVG
			}
			if err := encoder.EncodeToken(token); err != nil {
				return nil, 0, 0, errUnsupportedSVG
			}
		case xml.ProcInst:
			if token.Target != "xml" || nodes != 0 || rootClosed {
				return nil, 0, 0, errUnsupportedSVG
			}
		case xml.Directive:
			return nil, 0, 0, errUnsupportedSVG
		}
	}
	if !rootClosed || len(stack) != 0 || encoder.Flush() != nil || output.Len() > 2*svgMaxBytes {
		return nil, 0, 0, errUnsupportedSVG
	}
	return output.Bytes(), width, height, nil
}

func svgAttributes(input []xml.Attr, numbers *int) (map[string]string, error) {
	attributes := make(map[string]string, len(input))
	seen := make(map[xml.Name]bool, len(input))
	style := ""
	for _, attribute := range input {
		if seen[attribute.Name] {
			return nil, errUnsupportedSVG
		}
		seen[attribute.Name] = true
		if attribute.Name.Space == "xmlns" || (attribute.Name.Space == "" && attribute.Name.Local == "xmlns") {
			continue
		}
		if attribute.Name.Space != "" {
			return nil, errUnsupportedSVG
		}
		name, value := attribute.Name.Local, strings.TrimSpace(attribute.Value)
		if name == "style" {
			style = value
			continue
		}
		if name == "class" || name == "role" || strings.HasPrefix(name, "aria-") || name == "version" {
			continue
		}
		clean, err := svgAttribute(name, value, numbers)
		if err != nil {
			return nil, err
		}
		attributes[name] = clean
	}
	for _, declaration := range strings.Split(style, ";") {
		if strings.TrimSpace(declaration) == "" {
			continue
		}
		name, value, ok := strings.Cut(declaration, ":")
		if !ok {
			return nil, errUnsupportedSVG
		}
		name = strings.TrimSpace(name)
		clean, err := svgAttribute(name, strings.TrimSpace(value), numbers)
		if err != nil || name == "id" || name == "viewBox" || name == "transform" {
			return nil, errUnsupportedSVG
		}
		attributes[name] = clean
	}
	return attributes, nil
}

func svgAttribute(name, value string, numbers *int) (string, error) {
	if strings.ContainsAny(value, "\\\x00") || len(value) > svgMaxBytes {
		return "", errUnsupportedSVG
	}
	if svgNumberAttributes[name] {
		plain, unit := value, ""
		if strings.HasSuffix(value, "px") {
			plain, unit = strings.TrimSuffix(value, "px"), "px"
		} else if strings.HasSuffix(value, "%") {
			plain, unit = strings.TrimSuffix(value, "%"), "%"
		}
		values, err := svgNumbers(plain, "", numbers)
		if err != nil || len(values) != 1 || (name == "font-size" && (unit == "%" || values[0] <= 0 || values[0] > 1024)) {
			return "", errUnsupportedSVG
		}
		return strconv.FormatFloat(values[0], 'g', -1, 64) + unit, nil
	}
	switch name {
	case "fill", "stroke", "color":
		return svgPaint(value)
	case "d":
		_, err := svgNumbers(value, "MmLlHhVvCcSsQqTtAaZz", numbers)
		return value, err
	case "points", "viewBox", "stroke-dasharray":
		if name == "stroke-dasharray" && value == "none" {
			return value, nil
		}
		_, err := svgNumbers(value, "", numbers)
		return value, err
	case "transform":
		return svgTransform(value, numbers)
	case "font-family":
		if svgFontFamily.MatchString(value) {
			return value, nil
		}
	case "font-weight":
		if value == "normal" || value == "bold" || value == "bolder" || value == "lighter" || (len(value) == 3 && value[0] >= '1' && value[0] <= '9' && value[1:] == "00") {
			return value, nil
		}
	case "font-style":
		if value == "normal" || value == "italic" || value == "oblique" {
			return value, nil
		}
	case "text-anchor":
		if value == "start" || value == "middle" || value == "end" {
			return value, nil
		}
	case "dominant-baseline":
		if value == "auto" || value == "middle" || value == "central" || value == "hanging" || value == "alphabetic" || value == "text-before-edge" || value == "text-after-edge" {
			return value, nil
		}
	case "stroke-linecap":
		if value == "butt" || value == "round" || value == "square" {
			return value, nil
		}
	case "stroke-linejoin":
		if value == "miter" || value == "round" || value == "bevel" {
			return value, nil
		}
	case "fill-rule":
		if value == "nonzero" || value == "evenodd" {
			return value, nil
		}
	case "id":
		if len(value) <= 128 && svgFontFamily.MatchString(value) && !strings.ContainsAny(value, " ,'\t\r\n") {
			return value, nil
		}
	case "preserveAspectRatio":
		if value == "none" || value == "xMidYMid meet" || value == "xMidYMid" {
			return value, nil
		}
	}
	return "", errUnsupportedSVG
}

func svgPaint(value string) (string, error) {
	if strings.HasPrefix(value, "var(") && strings.HasSuffix(value, ")") {
		name, fallback, _ := strings.Cut(value[4:len(value)-1], ",")
		if mapped, ok := svgThemeColors[strings.TrimSpace(name)]; ok {
			return mapped, nil
		}
		value = strings.TrimSpace(fallback)
	}
	if svgHexColor.MatchString(value) || svgNamedColor.MatchString(value) || svgFunctionColor.MatchString(value) {
		return value, nil
	}
	return "", errUnsupportedSVG
}

func svgNumbers(value, commands string, count *int) ([]float64, error) {
	var values []float64
	for value != "" {
		value = strings.TrimLeft(value, " \t\r\n,")
		if value == "" {
			break
		}
		*count += 1
		if *count > svgMaxNumbers {
			return nil, errUnsupportedSVG
		}
		if strings.ContainsRune(commands, rune(value[0])) {
			value = value[1:]
			continue
		}
		number := svgNumber.FindString(value)
		if number == "" {
			return nil, errUnsupportedSVG
		}
		parsed, err := strconv.ParseFloat(number, 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || math.Abs(parsed) > 40_000_000 {
			return nil, errUnsupportedSVG
		}
		values = append(values, parsed)
		value = value[len(number):]
	}
	if len(values) == 0 {
		return nil, errUnsupportedSVG
	}
	return values, nil
}

func svgTransform(value string, numbers *int) (string, error) {
	original := value
	transforms := 0
	for strings.TrimSpace(value) != "" {
		name, rest, ok := strings.Cut(strings.TrimLeft(value, " \t\r\n,"), "(")
		if !ok || transforms >= 32 {
			return "", errUnsupportedSVG
		}
		arguments, next, ok := strings.Cut(rest, ")")
		if !ok {
			return "", errUnsupportedSVG
		}
		values, err := svgNumbers(arguments, "", numbers)
		if err != nil {
			return "", err
		}
		valid := false
		switch strings.TrimSpace(name) {
		case "translate":
			valid = len(values) == 1 || len(values) == 2
		case "rotate":
			valid = len(values) == 1 || len(values) == 3
		}
		if !valid {
			return "", errUnsupportedSVG
		}
		value = next
		transforms++
	}
	return original, nil
}

func svgViewport(attributes map[string]string) (int, int, error) {
	numbers := 0
	var box []float64
	var err error
	if value := attributes["viewBox"]; value != "" {
		box, err = svgNumbers(value, "", &numbers)
		if err != nil || len(box) != 4 || !svgValidSize(box[2], box[3]) {
			return 0, 0, errUnsupportedSVG
		}
	}
	dimension := func(value string) (float64, error) {
		if value == "" {
			return 0, nil
		}
		if strings.HasSuffix(value, "%") {
			parsed, err := strconv.ParseFloat(strings.TrimSuffix(value, "%"), 64)
			if err != nil || parsed <= 0 || parsed > 100 {
				return 0, errUnsupportedSVG
			}
			return 0, nil
		}
		parsed, err := strconv.ParseFloat(strings.TrimSuffix(value, "px"), 64)
		if err != nil || parsed <= 0 {
			return 0, errUnsupportedSVG
		}
		return parsed, nil
	}
	width, err := dimension(attributes["width"])
	if err != nil {
		return 0, 0, err
	}
	height, err := dimension(attributes["height"])
	if err != nil {
		return 0, 0, err
	}
	if width != 0 && height != 0 && !svgValidSize(width, height) {
		return 0, 0, errUnsupportedSVG
	}
	if len(box) == 4 {
		switch {
		case width == 0 && height == 0:
			width, height = box[2], box[3]
		case width == 0:
			width = height * box[2] / box[3]
		case height == 0:
			height = width * box[3] / box[2]
		}
		if !svgValidSize(width, height) {
			return 0, 0, errUnsupportedSVG
		}
	} else {
		if !svgValidSize(width, height) {
			return 0, 0, errUnsupportedSVG
		}
		attributes["viewBox"] = "0 0 " + strconv.FormatFloat(width, 'g', -1, 64) + " " + strconv.FormatFloat(height, 'g', -1, 64)
	}
	scale := math.Min(1, svgPreviewSide/math.Max(width, height))
	w, h := max(1, int(math.Round(width*scale))), max(1, int(math.Round(height*scale)))
	attributes["width"], attributes["height"] = strconv.Itoa(w), strconv.Itoa(h)
	if attributes["preserveAspectRatio"] == "" {
		attributes["preserveAspectRatio"] = "xMidYMid meet"
	}
	return w, h, nil
}

func svgValidSize(width, height float64) bool {
	return width >= 1e-6 && height >= 1e-6 && !math.IsNaN(width) && !math.IsNaN(height) &&
		!math.IsInf(width, 0) && !math.IsInf(height, 0) && width <= svgMaxPixels/height
}
