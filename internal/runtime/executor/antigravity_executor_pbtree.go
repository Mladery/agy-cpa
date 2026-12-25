package executor

// Minimal correct protobuf tree rewriting for the play-log replay templates.
//
// Templates are captured native LogRequest bodies. To alter timestamps, tier
// or region without corrupting wire lengths, bodies are parsed into a node
// tree, modified field-wise and re-encoded. Unknown fields are preserved in
// order so the emitted message stays byte-faithful to the capture except for
// the intended substitutions.

type pbNode struct {
	fieldNum  uint64
	wireType  uint64
	varint    uint64
	hasVarint bool
	bytes     []byte    // wire-type 2 payloads that stay opaque
	children  []*pbNode // decoded sub-message (only when parse succeeded)
	isMessage bool
}

func pbParse(b []byte) (*pbNode, bool) {
	root := &pbNode{fieldNum: 0, wireType: 2}
	i := 0
	for i < len(b) {
		tag, next, ok := pbVarint(b, i)
		if !ok {
			return nil, false
		}
		i = next
		node := &pbNode{fieldNum: tag >> 3, wireType: tag & 7}
		switch node.wireType {
		case 0:
			v, next2, ok2 := pbVarint(b, i)
			if !ok2 {
				return nil, false
			}
			node.varint, node.hasVarint = v, true
			i = next2
		case 1:
			if i+8 > len(b) {
				return nil, false
			}
			node.bytes = b[i : i+8]
			i += 8
		case 2:
			ln, next2, ok2 := pbVarint(b, i)
			if !ok2 || next2+int(ln) > len(b) {
				return nil, false
			}
			node.bytes = b[next2 : next2+int(ln)]
			i = next2 + int(ln)
		case 5:
			if i+4 > len(b) {
				return nil, false
			}
			node.bytes = b[i : i+4]
			i += 4
		default:
			return nil, false
		}
		root.children = append(root.children, node)
	}
	return root, true
}

func pbEncode(n *pbNode) []byte {
	var out []byte
	for _, c := range n.children {
		out = appendUvarint(out, c.fieldNum<<3|c.wireType)
		switch c.wireType {
		case 0:
			out = appendUvarint(out, c.varint)
		case 1:
			out = append(out, c.bytes...)
		case 5:
			out = append(out, c.bytes...)
		case 2:
			if c.isMessage && c.children != nil {
				inner := pbEncode(c)
				out = appendUvarint(out, uint64(len(inner)))
				out = append(out, inner...)
			} else {
				out = appendUvarint(out, uint64(len(c.bytes)))
				out = append(out, c.bytes...)
			}
		}
	}
	return out
}

func pbVarint(b []byte, i int) (uint64, int, bool) {
	var v uint64
	shift := uint(0)
	for j := i; j < len(b); j++ {
		v |= uint64(b[j]&0x7f) << shift
		if b[j]&0x80 == 0 {
			return v, j + 1, true
		}
		shift += 7
		if shift > 63 {
			return 0, i, false
		}
	}
	return 0, i, false
}

func appendUvarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

// pbFind returns the first child with the given field number.
func pbFind(n *pbNode, fieldNum uint64) *pbNode {
	for _, c := range n.children {
		if c.fieldNum == fieldNum {
			return c
		}
	}
	return nil
}

// pbDeepParse tries to recursively decode wire-type-2 children as messages.
// Decoding is best-effort: bytes payloads that do not parse cleanly remain
// opaque, which keeps unknown/foreign sub-messages byte-identical.
func pbDeepParse(n *pbNode, depth int) {
	if depth > 6 {
		return
	}
	for _, c := range n.children {
		if c.wireType != 2 || len(c.bytes) == 0 {
			continue
		}
		if sub, ok := pbParse(c.bytes); ok && looksLikeMessage(sub, len(c.bytes)) {
			c.children = sub.children
			c.isMessage = true
			pbDeepParse(c, depth+1)
		}
	}
}

// looksLikeMessage guards against decoding random bytes (e.g. UTF-8 strings
// such as "antigravity") as sub-messages: every consumed byte must form a
// valid tag/payload chain and at most tiny slack may remain.
func looksLikeMessage(root *pbNode, total int) bool {
	if root == nil || len(root.children) == 0 {
		return false
	}
	reencoded := pbEncode(root)
	return len(reencoded) == total
}
