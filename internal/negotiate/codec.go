package negotiate

import (
	"math"
	"mime"
	"strconv"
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

// RequestCodec normalizes Content-Type to a supported selector value. A
// bodyless request uses the historical protobuf fallback.
func (r *Resolver) RequestCodec(contentType string, hasBody bool) (string, bool) {
	if !hasBody {
		return adapter.MediaTypeProtobuf, true
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || r.codec(mediaType) == nil {
		return "", false
	}
	return mediaType, true
}

type acceptRange struct {
	typePart    string
	subtypePart string
	quality     float64
	order       int
}

// ResponseCodec applies Accept specificity and quality, breaking ties in
// favor of the request codec and then server preference order.
func (r *Resolver) ResponseCodec(acceptValues []string, requestCodec string) (string, bool) {
	joined := strings.TrimSpace(strings.Join(acceptValues, ","))
	if joined == "" {
		return requestCodec, true
	}
	ranges := parseAccept(joined)
	var selected string
	var bestQuality float64
	for _, a := range r.codecs {
		mediaType := a.MediaType()
		quality, ok := acceptedQuality(mediaType, ranges)
		if !ok || quality <= 0 {
			continue
		}
		if quality > bestQuality || quality == bestQuality && mediaType == requestCodec {
			selected = mediaType
			bestQuality = quality
		}
	}
	return selected, selected != ""
}

func parseAccept(value string) []acceptRange {
	parts := strings.Split(value, ",")
	ranges := make([]acceptRange, 0, len(parts))
	for order, part := range parts {
		mediaRange, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		pieces := strings.Split(strings.ToLower(mediaRange), "/")
		if len(pieces) != 2 || pieces[0] == "" || pieces[1] == "" || pieces[0] == "*" && pieces[1] != "*" {
			continue
		}
		quality := 1.0
		valid := true
		for name, value := range params {
			if !strings.EqualFold(name, "q") {
				valid = false
				break
			}
			quality, err = strconv.ParseFloat(value, 64)
			if err != nil || math.IsNaN(quality) || quality < 0 || quality > 1 {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		ranges = append(ranges, acceptRange{
			typePart:    pieces[0],
			subtypePart: pieces[1],
			quality:     quality,
			order:       order,
		})
	}
	return ranges
}

func acceptedQuality(mediaType string, ranges []acceptRange) (float64, bool) {
	parts := strings.Split(mediaType, "/")
	if len(parts) != 2 {
		return 0, false
	}
	bestSpecificity := -1
	bestOrder := len(ranges)
	quality := 0.0
	matched := false
	for _, mediaRange := range ranges {
		if mediaRange.typePart != "*" && mediaRange.typePart != parts[0] {
			continue
		}
		if mediaRange.subtypePart != "*" && mediaRange.subtypePart != parts[1] {
			continue
		}
		specificity := 0
		if mediaRange.typePart != "*" {
			specificity++
		}
		if mediaRange.subtypePart != "*" {
			specificity++
		}
		better := specificity > bestSpecificity
		if specificity == bestSpecificity {
			better = mediaRange.quality > quality ||
				mediaRange.quality == quality && mediaRange.order < bestOrder
		}
		if better {
			bestSpecificity = specificity
			bestOrder = mediaRange.order
			quality = mediaRange.quality
			matched = true
		}
	}
	return quality, matched
}
