package bitwarden

import (
	"encoding/binary"
	"errors"
	"math"
	"unicode/utf8"
)

// A small CBOR reader and writer for the COSE objects that Bitwarden keys and
// encrypted strings use. Reads are bounded: nesting depth, item count and every
// length are checked before anything is allocated. Indefinite lengths, floats
// and simple values are not supported.

const (
	cborMaxDepth = 8
	cborMaxItems = 1024
)

var errCBOR = errors.New("bitwarden: malformed CBOR")

const (
	cborUint  byte = 0
	cborNeg   byte = 1
	cborBytes byte = 2
	cborText  byte = 3
	cborArray byte = 4
	cborMap   byte = 5
	cborTag   byte = 6
)

// cborItem is one decoded or to-be-encoded CBOR data item.
type cborItem struct {
	major byte
	num   int64      // major 0 and 1: the value
	bytes []byte     // major 2
	text  string     // major 3
	items []cborItem // major 4: elements; major 6: the tagged item in items[0]
	pairs []cborPair // major 5
	tag   uint64     // major 6
}

type cborPair struct {
	key, value cborItem
}

type cborReader struct {
	data  []byte
	pos   int
	items int
}

// decodeCBOR reads one complete data item and fails on trailing bytes.
func decodeCBOR(data []byte) (cborItem, error) {
	r := &cborReader{data: data}
	item, err := r.item(0)
	if err != nil {
		return cborItem{}, err
	}
	if r.pos != len(r.data) {
		return cborItem{}, errCBOR
	}
	return item, nil
}

func (r *cborReader) take(n uint64) ([]byte, error) {
	if n > uint64(len(r.data)-r.pos) {
		return nil, errCBOR
	}
	out := r.data[r.pos : r.pos+int(n)]
	r.pos += int(n)
	return out, nil
}

func (r *cborReader) head() (byte, uint64, error) {
	first, err := r.take(1)
	if err != nil {
		return 0, 0, err
	}
	major, info := first[0]>>5, first[0]&0x1f
	var size int
	switch {
	case info < 24:
		return major, uint64(info), nil
	case info == 24:
		size = 1
	case info == 25:
		size = 2
	case info == 26:
		size = 4
	case info == 27:
		size = 8
	default:
		return 0, 0, errCBOR
	}
	raw, err := r.take(uint64(size))
	if err != nil {
		return 0, 0, err
	}
	switch size {
	case 1:
		return major, uint64(raw[0]), nil
	case 2:
		return major, uint64(binary.BigEndian.Uint16(raw)), nil
	case 4:
		return major, uint64(binary.BigEndian.Uint32(raw)), nil
	default:
		return major, binary.BigEndian.Uint64(raw), nil
	}
}

func (r *cborReader) item(depth int) (cborItem, error) {
	if depth > cborMaxDepth {
		return cborItem{}, errCBOR
	}
	r.items++
	if r.items > cborMaxItems {
		return cborItem{}, errCBOR
	}
	major, n, err := r.head()
	if err != nil {
		return cborItem{}, err
	}
	item := cborItem{major: major}
	switch major {
	case cborUint, cborNeg:
		if n > math.MaxInt64 {
			return cborItem{}, errCBOR
		}
		item.num = int64(n)
		if major == cborNeg {
			item.num = -1 - int64(n)
		}
	case cborBytes:
		raw, err := r.take(n)
		if err != nil {
			return cborItem{}, err
		}
		item.bytes = append([]byte{}, raw...)
	case cborText:
		raw, err := r.take(n)
		if err != nil {
			return cborItem{}, err
		}
		if !utf8.Valid(raw) {
			return cborItem{}, errCBOR
		}
		item.text = string(raw)
	case cborArray:
		if n > cborMaxItems || n > uint64(len(r.data)-r.pos) {
			return cborItem{}, errCBOR
		}
		for i := uint64(0); i < n; i++ {
			child, err := r.item(depth + 1)
			if err != nil {
				return cborItem{}, err
			}
			item.items = append(item.items, child)
		}
	case cborMap:
		if n > cborMaxItems || 2*n > uint64(len(r.data)-r.pos) {
			return cborItem{}, errCBOR
		}
		for i := uint64(0); i < n; i++ {
			key, err := r.item(depth + 1)
			if err != nil {
				return cborItem{}, err
			}
			value, err := r.item(depth + 1)
			if err != nil {
				return cborItem{}, err
			}
			item.pairs = append(item.pairs, cborPair{key: key, value: value})
		}
	case cborTag:
		inner, err := r.item(depth + 1)
		if err != nil {
			return cborItem{}, err
		}
		item.tag = n
		item.items = []cborItem{inner}
	default:
		return cborItem{}, errCBOR
	}
	return item, nil
}

// encodeCBOR writes an item with the shortest head for each length. The caller
// orders map pairs; COSE header maps are written in label order.
func encodeCBOR(item cborItem) []byte {
	switch item.major {
	case cborUint:
		return cborHead(cborUint, uint64(item.num))
	case cborNeg:
		return cborHead(cborNeg, uint64(-1-item.num))
	case cborBytes:
		return append(cborHead(cborBytes, uint64(len(item.bytes))), item.bytes...)
	case cborText:
		return append(cborHead(cborText, uint64(len(item.text))), item.text...)
	case cborArray:
		out := cborHead(cborArray, uint64(len(item.items)))
		for _, child := range item.items {
			out = append(out, encodeCBOR(child)...)
		}
		return out
	case cborMap:
		out := cborHead(cborMap, uint64(len(item.pairs)))
		for _, p := range item.pairs {
			out = append(out, encodeCBOR(p.key)...)
			out = append(out, encodeCBOR(p.value)...)
		}
		return out
	case cborTag:
		if len(item.items) != 1 {
			return nil
		}
		return append(cborHead(cborTag, item.tag), encodeCBOR(item.items[0])...)
	}
	return nil
}

func cborHead(major byte, n uint64) []byte {
	switch {
	case n < 24:
		return []byte{major<<5 | byte(n)}
	case n <= math.MaxUint8:
		return []byte{major<<5 | 24, byte(n)}
	case n <= math.MaxUint16:
		out := []byte{major<<5 | 25, 0, 0}
		binary.BigEndian.PutUint16(out[1:], uint16(n))
		return out
	case n <= math.MaxUint32:
		out := []byte{major<<5 | 26, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(out[1:], uint32(n))
		return out
	default:
		out := []byte{major<<5 | 27, 0, 0, 0, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint64(out[1:], n)
		return out
	}
}

func cborInt(v int64) cborItem {
	if v >= 0 {
		return cborItem{major: cborUint, num: v}
	}
	return cborItem{major: cborNeg, num: v}
}

func cborBytesItem(b []byte) cborItem { return cborItem{major: cborBytes, bytes: b} }

func cborTextItem(s string) cborItem { return cborItem{major: cborText, text: s} }

func cborArrayItem(items ...cborItem) cborItem { return cborItem{major: cborArray, items: items} }

func cborMapItem(pairs ...cborPair) cborItem { return cborItem{major: cborMap, pairs: pairs} }

func pair(key int64, value cborItem) cborPair {
	return cborPair{key: cborInt(key), value: value}
}

// intFields maps the integer labels of a map to their values. Any other key
// type or a repeated label is an error.
func intFields(m cborItem) (map[int64]cborItem, error) {
	if m.major != cborMap {
		return nil, errCBOR
	}
	out := make(map[int64]cborItem, len(m.pairs))
	for _, p := range m.pairs {
		if p.key.major != cborUint && p.key.major != cborNeg {
			return nil, errCBOR
		}
		if _, dup := out[p.key.num]; dup {
			return nil, errCBOR
		}
		out[p.key.num] = p.value
	}
	return out, nil
}
