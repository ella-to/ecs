package ecs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"reflect"
	"unsafe"
)

// This file turns component values into a canonical byte encoding, which is
// what Checksum hashes and AppendState/LoadState put on the wire.
//
// Hashing a struct's raw memory would be faster but wrong: padding bytes hold
// whatever was there before, so two equal components could hash differently.
// Instead each component type is compiled once into a short list of ops that
// visit only real field bytes, always little-endian and with int/uint widened
// to 64 bits, so the encoding is the same on every platform.

var errShortState = errors.New("ecs: state data is truncated")

// hostLittle reports whether numbers are laid out in memory exactly the way the
// encoding wants them, in which case runs of fields are copied as one block.
var hostLittle = func() bool {
	x := uint16(1)
	return *(*byte)(unsafe.Pointer(&x)) == 1
}()

type opKind uint8

const (
	opRaw    opKind = iota // n bytes already in canonical order
	opSwap                 // one n-byte number on a big-endian host
	opWord                 // int/uint/uintptr on a 32-bit host, widened to 64
	opUWord                // unsigned flavour of opWord
	opBool                 // n consecutive bools; decoded as b != 0
	opString               // string
	opSlice                // slice of elem
)

type codecOp struct {
	kind opKind
	off  uintptr
	n    uintptr
	elem *stateCodec
	typ  reflect.Type // slice type, for opSlice
}

type stateCodec struct {
	ops  []codecOp
	size uintptr
	flat bool // the whole value is one raw block: slices of it copy in bulk
	min  int  // fewest bytes one value can encode to, bounds untrusted lengths
}

// compileCodec builds the codec for t, or reports why t has no canonical
// encoding.
func compileCodec(t reflect.Type) (*stateCodec, error) {
	c := &stateCodec{size: t.Size()}
	if err := c.add(t, 0); err != nil {
		return nil, err
	}
	c.flat = len(c.ops) == 1 && c.ops[0].kind == opRaw && c.ops[0].n == c.size
	for _, op := range c.ops {
		switch op.kind {
		case opRaw, opSwap, opBool:
			c.min += int(op.n)
		case opWord, opUWord:
			c.min += 8
		default:
			c.min++
		}
	}
	return c, nil
}

func (c *stateCodec) push(kind opKind, off, n uintptr) {
	if k := len(c.ops); k > 0 && (kind == opRaw || kind == opBool) {
		if last := &c.ops[k-1]; last.kind == kind && last.off+last.n == off {
			last.n += n
			return
		}
	}
	c.ops = append(c.ops, codecOp{kind: kind, off: off, n: n})
}

func (c *stateCodec) add(t reflect.Type, off uintptr) error {
	switch t.Kind() {
	case reflect.Bool:
		c.push(opBool, off, 1)
	case reflect.Int8, reflect.Uint8:
		c.push(opRaw, off, 1)
	case reflect.Int16, reflect.Uint16, reflect.Int32, reflect.Uint32,
		reflect.Int64, reflect.Uint64, reflect.Float32, reflect.Float64:
		if hostLittle {
			c.push(opRaw, off, t.Size())
		} else {
			c.push(opSwap, off, t.Size())
		}
	case reflect.Complex64, reflect.Complex128:
		half := t.Size() / 2
		kind := opRaw
		if !hostLittle {
			kind = opSwap
		}
		c.push(kind, off, half)
		c.push(kind, off+half, half)
	case reflect.Int, reflect.Uint, reflect.Uintptr:
		switch {
		case hostLittle && bits.UintSize == 64:
			c.push(opRaw, off, 8)
		case t.Kind() == reflect.Int:
			c.push(opWord, off, 0)
		default:
			c.push(opUWord, off, 0)
		}
	case reflect.Array:
		et := t.Elem()
		for i := range t.Len() {
			if err := c.add(et, off+uintptr(i)*et.Size()); err != nil {
				return err
			}
		}
	case reflect.Struct:
		for f := range t.Fields() {
			if err := c.add(f.Type, off+f.Offset); err != nil {
				return fmt.Errorf("field %s: %w", f.Name, err)
			}
		}
	case reflect.String:
		c.ops = append(c.ops, codecOp{kind: opString, off: off})
	case reflect.Slice:
		elem, err := compileCodec(t.Elem())
		if err != nil {
			return fmt.Errorf("element: %w", err)
		}
		c.ops = append(c.ops, codecOp{kind: opSlice, off: off, elem: elem, typ: t})
	case reflect.Map:
		return fmt.Errorf("%s iterates in random order and has no deterministic encoding; use a slice", t)
	default:
		return fmt.Errorf("%s has no meaning outside this process", t)
	}
	return nil
}

func rawBytes(p unsafe.Pointer, n uintptr) []byte { return unsafe.Slice((*byte)(p), n) }

func (c *stateCodec) append(b []byte, p unsafe.Pointer) []byte {
	for i := range c.ops {
		op := &c.ops[i]
		q := unsafe.Add(p, op.off)
		switch op.kind {
		case opRaw, opBool:
			b = append(b, rawBytes(q, op.n)...)
		case opSwap:
			switch op.n {
			case 2:
				b = binary.LittleEndian.AppendUint16(b, *(*uint16)(q))
			case 4:
				b = binary.LittleEndian.AppendUint32(b, *(*uint32)(q))
			default:
				b = binary.LittleEndian.AppendUint64(b, *(*uint64)(q))
			}
		case opWord:
			b = binary.LittleEndian.AppendUint64(b, uint64(*(*int)(q)))
		case opUWord:
			b = binary.LittleEndian.AppendUint64(b, uint64(*(*uint)(q)))
		case opString:
			s := *(*string)(q)
			b = binary.AppendUvarint(b, uint64(len(s)))
			b = append(b, s...)
		case opSlice:
			// 0 means nil, n+1 means a slice of length n: systems may tell the
			// two apart, so the encoding has to as well.
			v := reflect.NewAt(op.typ, q).Elem()
			if v.IsNil() {
				b = append(b, 0)
				continue
			}
			n := v.Len()
			b = binary.AppendUvarint(b, uint64(n)+1)
			b = op.elem.appendN(b, v.UnsafePointer(), n)
		}
	}
	return b
}

// appendN encodes n values laid out back to back at p.
func (c *stateCodec) appendN(b []byte, p unsafe.Pointer, n int) []byte {
	if n == 0 || c.size == 0 {
		return b
	}
	if c.flat {
		return append(b, rawBytes(p, c.size*uintptr(n))...)
	}
	for i := range n {
		b = c.append(b, unsafe.Add(p, uintptr(i)*c.size))
	}
	return b
}

// decode fills the zeroed value at p and returns the rest of b. The input is
// treated as untrusted: every length is checked against what is left.
func (c *stateCodec) decode(b []byte, p unsafe.Pointer) ([]byte, error) {
	for i := range c.ops {
		op := &c.ops[i]
		q := unsafe.Add(p, op.off)
		switch op.kind {
		case opRaw:
			if uintptr(len(b)) < op.n {
				return nil, errShortState
			}
			copy(rawBytes(q, op.n), b)
			b = b[op.n:]
		case opBool:
			if uintptr(len(b)) < op.n {
				return nil, errShortState
			}
			for k := range op.n {
				*(*bool)(unsafe.Add(q, k)) = b[k] != 0
			}
			b = b[op.n:]
		case opSwap:
			if uintptr(len(b)) < op.n {
				return nil, errShortState
			}
			switch op.n {
			case 2:
				*(*uint16)(q) = binary.LittleEndian.Uint16(b)
			case 4:
				*(*uint32)(q) = binary.LittleEndian.Uint32(b)
			default:
				*(*uint64)(q) = binary.LittleEndian.Uint64(b)
			}
			b = b[op.n:]
		case opWord, opUWord:
			if len(b) < 8 {
				return nil, errShortState
			}
			*(*uint)(q) = uint(binary.LittleEndian.Uint64(b))
			b = b[8:]
		case opString:
			n, rest, err := readLen(b, 1)
			if err != nil {
				return nil, err
			}
			*(*string)(q) = string(rest[:n])
			b = rest[n:]
		case opSlice:
			n, k := binary.Uvarint(b)
			if k <= 0 {
				return nil, errShortState
			}
			b = b[k:]
			if n == 0 {
				continue
			}
			n--
			if n > uint64(len(b))/uint64(max(op.elem.min, 1)) {
				return nil, errShortState
			}
			v := reflect.MakeSlice(op.typ, int(n), int(n))
			reflect.NewAt(op.typ, q).Elem().Set(v)
			var err error
			if b, err = op.elem.decodeN(b, v.UnsafePointer(), int(n)); err != nil {
				return nil, err
			}
		}
	}
	return b, nil
}

func (c *stateCodec) decodeN(b []byte, p unsafe.Pointer, n int) ([]byte, error) {
	if n == 0 || c.size == 0 {
		return b, nil
	}
	if c.flat {
		total := c.size * uintptr(n)
		if uintptr(len(b)) < total {
			return nil, errShortState
		}
		copy(rawBytes(p, total), b)
		return b[total:], nil
	}
	var err error
	for i := range n {
		if b, err = c.decode(b, unsafe.Add(p, uintptr(i)*c.size)); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// readLen reads a length prefix and checks that n items of at least size bytes
// can still follow.
func readLen(b []byte, size int) (int, []byte, error) {
	n, k := binary.Uvarint(b)
	if k <= 0 || n > uint64(len(b)-k)/uint64(size) {
		return 0, nil, errShortState
	}
	return int(n), b[k:], nil
}

// holdsShared reports whether copying a t by assignment would leave the copy
// sharing mutable memory (slices or maps) with the original.
func holdsShared(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Slice, reflect.Map:
		return true
	case reflect.Array:
		return t.Len() > 0 && holdsShared(t.Elem())
	case reflect.Struct:
		for f := range t.Fields() {
			if holdsShared(f.Type) {
				return true
			}
		}
	}
	return false
}

// unshare replaces every slice and map inside the value at p with a private
// copy. Pointers, interfaces, funcs and chans stay shared on purpose: in a
// component they are handles to assets, not simulation state.
func unshare(t reflect.Type, p unsafe.Pointer) {
	switch t.Kind() {
	case reflect.Slice:
		v := reflect.NewAt(t, p).Elem()
		if v.IsNil() {
			return
		}
		n := v.Len()
		c := reflect.MakeSlice(t, n, n)
		reflect.Copy(c, v)
		v.Set(c)
		if et := t.Elem(); holdsShared(et) {
			base := c.UnsafePointer()
			for i := range n {
				unshare(et, unsafe.Add(base, uintptr(i)*et.Size()))
			}
		}
	case reflect.Map:
		v := reflect.NewAt(t, p).Elem()
		if v.IsNil() {
			return
		}
		c := reflect.MakeMapWithSize(t, v.Len())
		et := t.Elem()
		for it := v.MapRange(); it.Next(); {
			tmp := reflect.New(et)
			tmp.Elem().Set(it.Value())
			unshare(et, tmp.UnsafePointer())
			c.SetMapIndex(it.Key(), tmp.Elem())
		}
		v.Set(c)
	case reflect.Array:
		et := t.Elem()
		if !holdsShared(et) {
			return
		}
		for i := range t.Len() {
			unshare(et, unsafe.Add(p, uintptr(i)*et.Size()))
		}
	case reflect.Struct:
		for f := range t.Fields() {
			if holdsShared(f.Type) {
				unshare(f.Type, unsafe.Add(p, f.Offset))
			}
		}
	}
}

// hash64 is a fast, seedless 64-bit hash. hash/maphash would be the obvious
// choice but is seeded per process, which is exactly wrong here. It detects
// divergence; it does not resist deliberate collisions.
func hash64(b []byte) uint64 {
	const (
		m1 = 0x9E3779B185EBCA87
		m2 = 0xC2B2AE3D27D4EB4F
	)
	h := uint64(len(b))*m1 ^ m2
	for len(b) >= 8 {
		h = bits.RotateLeft64(h^binary.LittleEndian.Uint64(b)*m2, 31) * m1
		b = b[8:]
	}
	for _, c := range b {
		h = bits.RotateLeft64(h^uint64(c)*m1, 11) * m2
	}
	h ^= h >> 33
	h *= m2
	h ^= h >> 29
	h *= m1
	return h ^ h>>32
}

// stateName identifies a component or event type across processes.
func stateName(t reflect.Type) string { return t.PkgPath() + "|" + t.String() }
