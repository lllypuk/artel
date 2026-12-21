package acp

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type strictJSONContext uint8

const (
	jsonCtxAny strictJSONContext = iota
	jsonCtxInitFrame
	jsonCtxInitResult
	jsonCtxCapabilities
	jsonCtxBoolean
	jsonCtxFrame
	jsonCtxResult
	jsonCtxConfigOptionsArray
	jsonCtxConfigOption
	jsonCtxSelectOptionsArray
	jsonCtxSelectValue
	jsonCtxSelectChildArray
	jsonCtxSelectChild
	jsonCtxNonEmptyString
	jsonCtxActivityFrame
	jsonCtxActivityParams
	jsonCtxActivityUpdate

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
	initResultCanonicalKeys = map[string]string{
		"PROTOCOLVERSION":   "protocolVersion",
		"AGENTCAPABILITIES": "agentCapabilities",
		"AGENTINFO":         "agentInfo",
	}
	capabilitiesCanonicalKeys = map[string]string{
		"LOADSESSION": "loadSession",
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
	activityParamsCanonicalKeys = map[string]string{
		"SESSIONID": "sessionId",
		"UPDATE":    "update",
	}
	activityUpdateCanonicalKeys = map[string]string{
		"SESSIONUPDATE": "sessionUpdate",
		"TOOLCALLID":    "toolCallId",
		"KIND":          "kind",
		"STATUS":        "status",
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
	case jsonCtxFrame, jsonCtxInitFrame, jsonCtxActivityFrame:
		return frameCanonicalKeys
	case jsonCtxActivityParams:
		return activityParamsCanonicalKeys
	case jsonCtxActivityUpdate:
		return activityUpdateCanonicalKeys
	case jsonCtxInitResult:
		return initResultCanonicalKeys
	case jsonCtxCapabilities:
		return capabilitiesCanonicalKeys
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
	case jsonCtxActivityFrame, jsonCtxActivityParams, jsonCtxActivityUpdate:
		return activityChildContext(ctx, key)
	case jsonCtxInitFrame:
		if key == "result" {
			return jsonCtxInitResult
		}
	case jsonCtxInitResult:
		if key == "agentCapabilities" {
			return jsonCtxCapabilities
		}
	case jsonCtxCapabilities:
		if key == "loadSession" {
			return jsonCtxBoolean
		}
	case jsonCtxFrame:
		if key == "result" {
			return jsonCtxResult
		}
	case jsonCtxResult:
		if key == "configOptions" {
			return jsonCtxConfigOptionsArray
		}
		if key == "sessionId" {
			return jsonCtxNonEmptyString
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

func validStrictSessionFrameJSON(raw []byte) bool {
	return validStrictFrameJSON(raw, jsonCtxFrame)
}

// validStrictFrameJSON checks wire data for ambiguity lost by encoding/json.
func validStrictFrameJSON(raw []byte, ctx strictJSONContext) bool {
	if !utf8.Valid(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if !validateStrictJSONValue(dec, ctx, 0) {
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		return false
	}
	return validStrictJSONSurrogates(raw)
}

// validStrictJSONSurrogates checks that every JSON string literal in raw pairs
// UTF-16 surrogate escapes properly (matching internal/jsonwire/text.go). The
// caller has already validated raw as syntactically valid UTF-8 JSON.
func validStrictJSONSurrogates(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			continue
		}
		end, ok := validJSONStringSurrogates(raw, i)
		if !ok {
			return false
		}
		i = end
	}
	return true
}

func validJSONStringSurrogates(raw []byte, start int) (int, bool) {
	var high bool
	for i := start + 1; i < len(raw); i++ {
		switch raw[i] {
		case '"':
			return i, !high
		case '\\':
			if i+1 >= len(raw) {
				return 0, false
			}
			if raw[i+1] != 'u' {
				if high {
					return 0, false
				}
				i++ // Escaped backslash (among others) is not a Unicode escape.
				continue
			}
			if i+6 > len(raw) {
				return 0, false
			}
			code, err := strconv.ParseUint(string(raw[i+2:i+6]), 16, 16)
			if err != nil {
				return 0, false
			}
			low := code >= 0xdc00 && code <= 0xdfff
			if high != low {
				return 0, false
			}
			high = code >= 0xd800 && code <= 0xdbff
			i += 5
		default:
			if high {
				return 0, false
			}
		}
	}
	return 0, false
}

func validateStrictJSONValue(dec *json.Decoder, ctx strictJSONContext, depth int) bool {
	if depth > maxStrictJSONDepth {
		return false
	}
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	if ctx == jsonCtxBoolean {
		_, ok := tok.(bool)
		return ok
	}
	if ctx == jsonCtxNonEmptyString {
		s, ok := tok.(string)
		return ok && s != ""
	}
	if delim, ok := tok.(json.Delim); ok {
		switch delim {
		case '{':
			if ctx == jsonCtxConfigOptionsArray || ctx == jsonCtxSelectOptionsArray || ctx == jsonCtxSelectChildArray {
				return false
			}
			return validateStrictJSONObject(dec, ctx, depth+1)
		case '[':
			switch ctx {
			case jsonCtxAny, jsonCtxConfigOptionsArray, jsonCtxSelectOptionsArray, jsonCtxSelectChildArray:
				return validateStrictJSONArray(dec, elemContextForArray(ctx), depth+1)
			default:
				return false
			}
		default:
			return false
		}
	}
	// Expected objects and arrays must not be primitives or null.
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
	if (ctx == jsonCtxFrame || ctx == jsonCtxInitFrame) && (folded == "ERROR" || folded == "METHOD" || folded == "PARAMS") {
		return "", false
	}
	if ctx == jsonCtxActivityFrame && (folded == "ID" || folded == "ERROR" || folded == "RESULT") {
		return "", false
	}
	if ctx == jsonCtxSelectChild && (key == "group" || key == "options") {
		return "", false
	}
	return folded, true
}

func validateStrictObjectPostCheck(ctx strictJSONContext, seen map[string]struct{}) bool {
	switch ctx {
	case jsonCtxInitResult:
		// The normal handshake already checks that the version is 1.
		_, ok := seen["PROTOCOLVERSION"]
		return ok
	case jsonCtxFrame, jsonCtxInitFrame:
		_, hasVersion := seen["JSONRPC"]
		_, hasID := seen["ID"]
		_, hasResult := seen["RESULT"]
		return hasVersion && hasID && hasResult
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
