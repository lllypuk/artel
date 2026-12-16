package acp

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

type strictJSONContext uint8

const (
	jsonCtxAny strictJSONContext = iota
	jsonCtxFrame
	jsonCtxResult
	jsonCtxConfigOptionsArray
	jsonCtxConfigOption
	jsonCtxSelectOptionsArray
	jsonCtxSelectValue
	jsonCtxSelectChildArray
	jsonCtxSelectChild

	maxStrictJSONDepth = 32
)

var (
	frameCanonicalKeys = map[string]string{
		"JSONRPC": "jsonrpc",
		"ID":      "id",
		"METHOD":  "method",
		"PARAMS":  "params",
		"RESULT":  "result",
		"ERROR":   "error",
	}
	resultCanonicalKeys = map[string]string{
		"SESSIONID":     "sessionId",
		"CONFIGOPTIONS": "configOptions",
	}
	configOptionCanonicalKeys = map[string]string{
		"ID":           "id",
		"TYPE":         "type",
		"CATEGORY":     "category",
		"CURRENTVALUE": "currentValue",
		"OPTIONS":      "options",
	}
	selectCanonicalKeys = map[string]string{
		"GROUP":   "group",
		"VALUE":   "value",
		"OPTIONS": "options",
	}
)

// canonicalFoldRune returns the smallest rune in r's unicode.SimpleFold orbit,
// yielding a unique representative for strings.EqualFold equivalence classes.
func canonicalFoldRune(r rune) rune {
	if r < utf8.RuneSelf {
		if 'a' <= r && r <= 'z' {
			return r - ('a' - 'A')
		}
		return r
	}
	minR := r
	for cur := unicode.SimpleFold(r); cur != r; cur = unicode.SimpleFold(cur) {
		if cur < minR {
			minR = cur
		}
	}
	return minR
}

func foldKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		b.WriteRune(canonicalFoldRune(r))
	}
	return b.String()
}

func canonicalKeysForContext(ctx strictJSONContext) map[string]string {
	switch ctx {
	case jsonCtxFrame:
		return frameCanonicalKeys
	case jsonCtxResult:
		return resultCanonicalKeys
	case jsonCtxConfigOption:
		return configOptionCanonicalKeys
	case jsonCtxSelectValue, jsonCtxSelectChild:
		return selectCanonicalKeys
	default:
		return nil
	}
}

func childContextForKey(ctx strictJSONContext, key string) strictJSONContext {
	switch ctx {
	case jsonCtxFrame:
		if key == "result" {
			return jsonCtxResult
		}
	case jsonCtxResult:
		if key == "configOptions" {
			return jsonCtxConfigOptionsArray
		}
	case jsonCtxConfigOption:
		if key == "options" {
			return jsonCtxSelectOptionsArray
		}
	case jsonCtxSelectValue:
		if key == "options" {
			return jsonCtxSelectChildArray
		}
	}
	return jsonCtxAny
}

func elemContextForArray(ctx strictJSONContext) strictJSONContext {
	switch ctx {
	case jsonCtxConfigOptionsArray:
		return jsonCtxConfigOption
	case jsonCtxSelectOptionsArray:
		return jsonCtxSelectValue
	case jsonCtxSelectChildArray:
		return jsonCtxSelectChild
	default:
		return jsonCtxAny
	}
}

// validStrictSessionFrameJSON validates the raw JSON-RPC response frame before
// encoding/json struct decoding can merge duplicate or case-folded keys. It is
// used exclusively to gate automatic SetupMissingModelOption retries.
func validStrictSessionFrameJSON(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if !validateStrictJSONValue(dec, jsonCtxFrame, 0) {
		return false
	}
	_, err := dec.Token()
	return err == io.EOF
}

func validateStrictJSONValue(dec *json.Decoder, ctx strictJSONContext, depth int) bool {
	if depth > maxStrictJSONDepth {
		return false
	}
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	if delim, ok := tok.(json.Delim); ok {
		switch delim {
		case '{':
			if ctx == jsonCtxConfigOptionsArray || ctx == jsonCtxSelectOptionsArray || ctx == jsonCtxSelectChildArray {
				return false
			}
			return validateStrictJSONObject(dec, ctx, depth+1)
		case '[':
			if ctx == jsonCtxFrame || ctx == jsonCtxResult || ctx == jsonCtxConfigOption || ctx == jsonCtxSelectValue || ctx == jsonCtxSelectChild {
				return false
			}
			return validateStrictJSONArray(dec, elemContextForArray(ctx), depth+1)
		default:
			return false
		}
	}
	// Structural containers expected for session result / options must not be primitives or null.
	return ctx == jsonCtxAny
}

func validateStrictJSONArray(dec *json.Decoder, elemCtx strictJSONContext, depth int) bool {
	for dec.More() {
		if !validateStrictJSONValue(dec, elemCtx, depth) {
			return false
		}
	}
	end, err := dec.Token()
	return err == nil && end == json.Delim(']')
}

func validateStrictObjectKey(ctx strictJSONContext, seen map[string]struct{}, key string) (string, bool) {
	folded := foldKey(key)
	if _, dup := seen[folded]; dup {
		return "", false
	}
	if canonical := canonicalKeysForContext(ctx); canonical != nil {
		if want, ok := canonical[folded]; ok && key != want {
			return "", false
		}
	}
	if ctx == jsonCtxSelectChild && (key == "group" || key == "options") {
		return "", false
	}
	return folded, true
}

func validateStrictObjectPostCheck(ctx strictJSONContext, seen map[string]struct{}) bool {
	switch ctx {
	case jsonCtxFrame:
		_, ok := seen["RESULT"]
		return ok
	case jsonCtxResult:
		_, ok := seen["CONFIGOPTIONS"]
		return ok
	case jsonCtxSelectValue:
		_, hasValue := seen["VALUE"]
		_, hasGroup := seen["GROUP"]
		_, hasOptions := seen["OPTIONS"]
		if hasValue && (hasGroup || hasOptions) {
			return false
		}
	}
	return true
}

func validateStrictJSONObject(dec *json.Decoder, ctx strictJSONContext, depth int) bool {
	seen := make(map[string]struct{})
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := tok.(string)
		if !ok {
			return false
		}
		folded, ok := validateStrictObjectKey(ctx, seen, key)
		if !ok {
			return false
		}
		seen[folded] = struct{}{}
		if !validateStrictJSONValue(dec, childContextForKey(ctx, key), depth) {
			return false
		}
	}
	end, err := dec.Token()
	if err != nil || end != json.Delim('}') {
		return false
	}
	return validateStrictObjectPostCheck(ctx, seen)
}
