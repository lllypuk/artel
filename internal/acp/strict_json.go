package acp

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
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
	frameCanonicalKeys        = []string{"jsonrpc", "id", "method", "params", "result", "error"}
	resultCanonicalKeys       = []string{"sessionId", "configOptions"}
	configOptionCanonicalKeys = []string{"id", "type", "category", "currentValue", "options"}
	selectCanonicalKeys       = []string{"group", "value", "options"}
)

func hasFoldDuplicate(seen []string, key string) bool {
	for _, prev := range seen {
		if strings.EqualFold(prev, key) {
			return true
		}
	}
	return false
}

func hasCanonicalCaseMismatch(key string, canonical []string) bool {
	for _, want := range canonical {
		if strings.EqualFold(key, want) && key != want {
			return true
		}
	}
	return false
}

func canonicalKeysForContext(ctx strictJSONContext) []string {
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

func validateStrictObjectKeys(ctx strictJSONContext, seen []string, key string) bool {
	if hasFoldDuplicate(seen, key) || hasCanonicalCaseMismatch(key, canonicalKeysForContext(ctx)) {
		return false
	}
	if ctx == jsonCtxSelectChild && (key == "group" || key == "options") {
		return false
	}
	return true
}

func validateStrictObjectPostCheck(ctx strictJSONContext, seen []string) bool {
	switch ctx {
	case jsonCtxFrame:
		return hasExactKey(seen, "result")
	case jsonCtxResult:
		return hasExactKey(seen, "configOptions")
	case jsonCtxSelectValue:
		if hasExactKey(seen, "value") && (hasExactKey(seen, "group") || hasExactKey(seen, "options")) {
			return false
		}
	}
	return true
}

func hasExactKey(keys []string, want string) bool {
	for _, k := range keys {
		if k == want {
			return true
		}
	}
	return false
}

func validateStrictJSONObject(dec *json.Decoder, ctx strictJSONContext, depth int) bool {
	var seen []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := tok.(string)
		if !ok || !validateStrictObjectKeys(ctx, seen, key) {
			return false
		}
		seen = append(seen, key)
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
