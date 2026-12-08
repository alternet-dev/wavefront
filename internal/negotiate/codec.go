package negotiate

import (
	"iter"
	"mime"
	"strings"

	"github.com/alternet-dev/wavefront/internal/adapter"
	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/wireerror"
)

// Selector identifies the route, version, bundle refinements, and both
// negotiated media types for one request.
type Selector struct {
	Path, Method, Version       string
	Attributes                  bundle.Selectors
	RequestCodec, ResponseCodec string
}

// Resolution binds the request and response adapters to the same snapshot as
// the contract, including its descriptors and discriminator mappings.
type Resolution struct {
	Contract *bundle.Contract
	Decoder  adapter.Adapter
	Encoder  adapter.Adapter
}

// Only codecs offered through HTTP negotiation identify a media type here.
type httpAdapter interface {
	adapter.Adapter
	MediaType() string
}

// Resolver owns the codecs offered for one immutable bundle snapshot.
type Resolver struct {
	bundle *bundle.Bundle
	codecs []httpAdapter // in server preference order
}

func NewResolver(b *bundle.Bundle) *Resolver {
	return &Resolver{
		bundle: b,
		codecs: []httpAdapter{adapter.NewProtoJSON(b), adapter.NewJSONJSON(b)},
	}
}

func (r *Resolver) Bundle() *bundle.Bundle { return r.bundle }

func (r *Resolver) codec(mediaType string) httpAdapter {
	for _, a := range r.codecs {
		if a.MediaType() == mediaType {
			return a
		}
	}
	return nil
}

// Resolve selects the binding and both codecs from the request key. Each
// codec uses the frozen external message types named by the binding.
func (r *Resolver) Resolve(s Selector) (Resolution, *wireerror.Error) {
	decoder := r.codec(s.RequestCodec)
	if decoder == nil {
		return Resolution{}, wireerror.UnsupportedMediaType("unsupported request codec " + s.RequestCodec)
	}
	encoder := r.codec(s.ResponseCodec)
	if encoder == nil {
		return Resolution{}, wireerror.NotAcceptable("unsupported response codec " + s.ResponseCodec)
	}
	c, werr := Resolve(r.bundle, s.Path, s.Method, s.Version, s.Attributes)
	if werr != nil {
		return Resolution{}, werr
	}
	return Resolution{Contract: c, Decoder: decoder, Encoder: encoder}, nil
}

// RequestCodec selects the decoder from the single Content-Type field on a
// request with a body. A bodyless request uses the protobuf fallback.
func (r *Resolver) RequestCodec(contentTypes []string, hasBody bool) (string, bool) {
	if !hasBody {
		return adapter.MediaTypeProtobuf, true
	}
	if len(contentTypes) != 1 {
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(contentTypes[0])
	if err != nil || r.codec(mediaType) == nil {
		return "", false
	}
	return mediaType, true
}

// ResponseCodec applies Accept specificity and quality, breaking ties in
// favor of the request codec and then server preference order.
func (r *Resolver) ResponseCodec(acceptValues []string, requestCodec string) (string, bool) {
	if len(acceptValues) == 0 {
		return requestCodec, true
	}

	// Keep the best match for each offered codec as ranges arrive.
	type match struct{ specificity, quality int }
	matches := make([]match, len(r.codecs))
	for item := range acceptItems(acceptValues) {
		pattern, quality := parseAcceptRange(item)
		if pattern == "" {
			continue
		}
		for i, a := range r.codecs {
			specificity := rangeSpecificity(pattern, a.MediaType())
			if specificity == 0 {
				continue
			}
			best := matches[i]
			if specificity > best.specificity || specificity == best.specificity && quality > best.quality {
				matches[i] = match{specificity, quality}
			}
		}
	}

	var selected string
	var bestQuality int
	for i, m := range matches {
		if m.quality == 0 {
			continue
		}
		mediaType := r.codecs[i].MediaType()
		if m.quality > bestQuality || m.quality == bestQuality && mediaType == requestCodec {
			selected = mediaType
			bestQuality = m.quality
		}
	}
	return selected, selected != ""
}

// acceptItems yields slices of the header lines. A comma delimits an item
// only outside a quoted string, including when a quoted pair escapes a quote.
func acceptItems(values []string) iter.Seq[string] {
	return func(yield func(string) bool) {
		var quoted bool
		for _, line := range values {
			start := 0
			if quoted {
				// This item's quoted parameter spans field lines. Neither
				// offered media type has parameters, so it cannot match.
				start = -1
			}
			for i := 0; i < len(line); i++ {
				switch line[i] {
				case '"':
					quoted = !quoted
				case '\\':
					if quoted {
						i++
					}
				case ',':
					if quoted {
						continue
					}
					if start >= 0 && start < i && !yield(line[start:i]) {
						return
					}
					start = i + 1
				}
			}
			if !quoted && start >= 0 && start < len(line) && !yield(line[start:]) {
				return
			}
		}
	}
}

// Both codecs offer a bare media type. Only an optional weight can apply.
func parseAcceptRange(item string) (string, int) {
	pattern, params, _ := strings.Cut(item, ";")
	quality := 1000
	hasWeight := false
	for param := range strings.SplitSeq(params, ";") {
		param = strings.Trim(param, " \t")
		if param == "" {
			continue
		}
		name, value, found := strings.Cut(param, "=")
		if !found || !strings.EqualFold(name, "q") || hasWeight {
			return "", 0
		}
		var valid bool
		quality, valid = parseQuality(value)
		if !valid {
			return "", 0
		}
		hasWeight = true
	}
	return strings.Trim(pattern, " \t"), quality
}

// parseQuality returns a qvalue in thousandths (RFC 9110 section 12.4.2).
func parseQuality(value string) (int, bool) {
	if len(value) == 0 || len(value) > 5 || value[0] != '0' && value[0] != '1' {
		return 0, false
	}
	if len(value) > 1 && value[1] != '.' {
		return 0, false
	}
	quality := int(value[0]-'0') * 1000
	place := 100
	for i := 2; i < len(value); i++ {
		digit := value[i] - '0'
		if digit > 9 {
			return 0, false
		}
		quality += int(digit) * place
		place /= 10
	}
	return quality, quality <= 1000
}

func rangeSpecificity(pattern, mediaType string) int {
	if pattern == "*/*" {
		return 1
	}
	specificity := 3
	if prefix, wildcard := strings.CutSuffix(pattern, "/*"); wildcard {
		pattern = prefix
		mediaType, _, _ = strings.Cut(mediaType, "/")
		specificity = 2
	}
	// Registered media types are ASCII. The length check excludes Unicode
	// characters that would otherwise case-fold to an ASCII letter.
	if len(pattern) == len(mediaType) && strings.EqualFold(pattern, mediaType) {
		return specificity
	}
	return 0
}
