package proxy

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"io"
	"strings"
)

// decodeBody undoes a Content-Encoding. aisense asks every upstream for plain
// bodies (buildUpstreamRequest), but a server may compress anyway, and a gzip
// error body matches no policy rule: it would reach the client as a final
// answer while other upstreams could still serve the request.
func decodeBody(encoding string, body []byte) ([]byte, bool) {
	var reader io.Reader
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, false
		}
		reader = gz
	case "deflate":
		// HTTP deflate is zlib-wrapped; some servers send the raw stream.
		if zr, err := zlib.NewReader(bytes.NewReader(body)); err == nil {
			reader = zr
		} else {
			reader = flate.NewReader(bytes.NewReader(body))
		}
	default:
		return nil, false
	}
	plain, err := io.ReadAll(io.LimitReader(reader, 64<<20))
	if err != nil {
		return nil, false
	}
	return plain, true
}

// decode replaces a compressed buffered body with the plain one, and drops the
// headers that described the compressed bytes.
func (fr *forwardResult) decode() {
	if fr == nil || fr.header == nil {
		return
	}
	plain, ok := decodeBody(fr.header.Get("Content-Encoding"), fr.body)
	if !ok {
		return
	}
	fr.body = plain
	fr.header.Del("Content-Encoding")
	fr.header.Del("Content-Length")
}
