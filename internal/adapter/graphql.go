package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"unicode/utf8"

	"github.com/alternet-dev/wavefront/internal/wireerror"
)

const (
	graphQLPath              = "/graphql"
	mediaTypeJSON            = "application/json"
	mediaTypeGraphQLResponse = "application/graphql-response+json"
)

var graphQLName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// GraphQL implements the JSON envelope defined by GraphQL over HTTP. Unlike
// ProtoJSON, it does not use a binding's route or fixed message descriptors:
// every request targets POST /graphql and the upstream response already has
// the shape selected by the GraphQL document.
//
// Unrecognized request properties pass through unchanged. Document syntax
// and schema validation belong to the upstream GraphQL server.
// This adapter validates only the HTTP request and response envelope so broken
// JSON is reported through wavefront's typed error path.
type GraphQL struct{}

func NewGraphQL() *GraphQL { return &GraphQL{} }

func (*GraphQL) DecodeRequest(_ Binding, in []byte) (UpstreamCall, *wireerror.Error) {
	if err := validateGraphQLRequest(in); err != nil {
		return UpstreamCall{}, wireerror.DecodeFailed("request body is not a valid GraphQL-over-HTTP envelope: " + err.Error())
	}
	return UpstreamCall{
		Method:      "POST",
		Path:        graphQLPath,
		Body:        in,
		ContentType: mediaTypeJSON,
	}, nil
}

func (*GraphQL) EncodeResponse(_ Binding, upstreamJSON []byte) ([]byte, string, *wireerror.Error) {
	return encodeGraphQLResponse(http.StatusOK, upstreamJSON)
}

// EncodeError validates a declared response with its HTTP status. A GraphQL
// response with non-null data requires a 2xx status.
func (*GraphQL) EncodeError(_ Binding, status int, upstreamJSON []byte) ([]byte, string, *wireerror.Error) {
	return encodeGraphQLResponse(status, upstreamJSON)
}

func encodeGraphQLResponse(status int, in []byte) ([]byte, string, *wireerror.Error) {
	if err := validateGraphQLResponse(status, in); err != nil {
		return nil, "", wireerror.UpstreamError("upstream body is not a valid GraphQL response envelope: " + err.Error())
	}
	return in, mediaTypeGraphQLResponse, nil
}

func validateGraphQLRequest(in []byte) error {
	obj, err := decodeGraphQLEnvelope(in)
	if err != nil {
		return err
	}

	if _, ok := obj["query"]; !ok {
		return errors.New("query is required")
	}
	for name, raw := range obj {
		switch name {
		case "query":
			if !isJSONString(raw) {
				return errors.New("query must be a string")
			}
		case "operationName":
			if !isJSONNull(raw) && !isJSONString(raw) {
				return errors.New("operationName must be a string or null")
			}
		case "variables", "extensions":
			if err := validateNullableObject(raw); err != nil {
				return fmt.Errorf("%s must be an object or null", name)
			}
		}
	}
	return nil
}

func validateGraphQLResponse(status int, in []byte) error {
	obj, err := decodeGraphQLEnvelope(in)
	if err != nil {
		return err
	}
	for name := range obj {
		if name != "data" && name != "errors" && name != "extensions" {
			return fmt.Errorf("%s is not a permitted response member", name)
		}
	}

	dataRaw, hasData := obj["data"]
	errorsRaw, hasErrors := obj["errors"]
	if !hasData && !hasErrors {
		return errors.New("data or errors is required")
	}
	if hasData && isJSONNull(dataRaw) && !hasErrors {
		return errors.New("errors is required when data is null")
	}
	if hasData && !isJSONNull(dataRaw) {
		if _, err := decodeJSONObject(dataRaw); err != nil {
			return errors.New("data must be an object or null")
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("non-null data requires a 2xx HTTP status, got %d", status)
		}
	}
	if hasErrors {
		var entries []json.RawMessage
		if err := json.Unmarshal(errorsRaw, &entries); err != nil || len(entries) == 0 {
			return errors.New("errors must be a non-empty array")
		}
		for _, entry := range entries {
			errorObject, err := decodeJSONObject(entry)
			if err != nil {
				return errors.New("each errors entry must be an object")
			}
			messageRaw, ok := errorObject["message"]
			if !ok {
				return errors.New("each errors entry must contain message")
			}
			if !isJSONString(messageRaw) {
				return errors.New("each errors entry message must be a string")
			}
			if extensionsRaw, ok := errorObject["extensions"]; ok {
				if _, err := decodeJSONObject(extensionsRaw); err != nil {
					return errors.New("each errors entry extensions must be an object")
				}
			}
			if locationsRaw, ok := errorObject["locations"]; ok {
				if err := validateErrorLocations(locationsRaw); err != nil {
					return err
				}
			}
			if pathRaw, ok := errorObject["path"]; ok {
				if err := validateErrorPath(pathRaw); err != nil {
					return err
				}
			}
		}
	}
	if extensionsRaw, ok := obj["extensions"]; ok {
		if _, err := decodeJSONObject(extensionsRaw); err != nil {
			return errors.New("extensions must be an object")
		}
	}
	return nil
}

func decodeGraphQLEnvelope(in []byte) (map[string]json.RawMessage, error) {
	if !utf8.Valid(in) {
		return nil, errors.New("body must be valid UTF-8")
	}
	obj, err := decodeJSONObject(in)
	if err != nil {
		return nil, err
	}
	// Unmarshal checks the complete document and its nesting depth. Check for
	// duplicate names before forwarding the original bytes to another decoder.
	decoder := json.NewDecoder(bytes.NewReader(in))
	decoder.UseNumber()
	if err := validateJSONValue(decoder); err != nil {
		return nil, err
	}
	return obj, nil
}

func decodeJSONObject(in []byte) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(in, &obj); err != nil || obj == nil {
		return nil, errors.New("body must be one JSON object")
	}
	return obj, nil
}

func validateErrorLocations(in []byte) error {
	var locations []json.RawMessage
	if err := json.Unmarshal(in, &locations); err != nil || locations == nil {
		return errors.New("each errors entry locations must be an array")
	}
	for _, location := range locations {
		obj, err := decodeJSONObject(location)
		if err != nil {
			return errors.New("each errors entry location must be an object")
		}
		for _, name := range []string{"line", "column"} {
			raw, ok := obj[name]
			if !ok || !isPositiveInteger(raw) {
				return fmt.Errorf("each errors entry location %s must be a positive integer", name)
			}
		}
	}
	return nil
}

func validateErrorPath(in []byte) error {
	var path []json.RawMessage
	if err := json.Unmarshal(in, &path); err != nil || path == nil {
		return errors.New("each errors entry path must be an array")
	}
	if len(path) == 0 || !isGraphQLName(path[0]) {
		return errors.New("each errors entry path must start with a response field name")
	}
	for _, segment := range path[1:] {
		if isGraphQLName(segment) {
			continue
		}
		index, err := strconv.ParseInt(string(segment), 10, 64)
		if err != nil || index < 0 {
			return errors.New("each errors entry path segment must be a response field name or a non-negative integer")
		}
	}
	return nil
}

func isGraphQLName(raw json.RawMessage) bool {
	if !isJSONString(raw) {
		return false
	}
	var name string
	return json.Unmarshal(raw, &name) == nil && graphQLName.MatchString(name)
}

func isPositiveInteger(in []byte) bool {
	var value int64
	return json.Unmarshal(in, &value) == nil && value > 0
}

func validateJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch token := token.(type) {
	case json.Delim:
		switch token {
		case '{':
			members := make(map[string]struct{})
			for decoder.More() {
				nameToken, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := nameToken.(string)
				if !ok {
					return errors.New("object member name is not a string")
				}
				if _, duplicate := members[name]; duplicate {
					return errors.New("body must have unique object member names")
				}
				members[name] = struct{}{}
				if err := validateJSONValue(decoder); err != nil {
					return err
				}
			}
			_, err := decoder.Token()
			return err
		case '[':
			for decoder.More() {
				if err := validateJSONValue(decoder); err != nil {
					return err
				}
			}
			_, err := decoder.Token()
			return err
		default:
			return errors.New("unexpected JSON delimiter")
		}
	}
	return nil
}

func validateNullableObject(in []byte) error {
	if isJSONNull(in) {
		return nil
	}
	_, err := decodeJSONObject(in)
	return err
}

func isJSONNull(in []byte) bool {
	return bytes.Equal(bytes.TrimSpace(in), []byte("null"))
}

func isJSONString(raw json.RawMessage) bool {
	// RawMessage values from Unmarshal start at the first byte of the value.
	return len(raw) != 0 && raw[0] == '"'
}
