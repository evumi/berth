package edge

import (
	"encoding/binary"
	"sync"
)

// powWasmMemoryOffset is the linear memory offset where callers write `<challenge>:`
// before invoking the exported `solve` or `sha256` functions.
const (
	powWasmMsgOffset    = 0x400
	powWasmDigestOffset = 0x140
)

var (
	powWasmOnce sync.Once
	powWasmBuf  []byte
)

// powWasmBytes returns a self-contained WebAssembly 1.0 module (~1 KiB) implementing
// FIPS 180-4 SHA-256 and a tight Proof-of-Work nonce search loop.
//
// Exports:
//   - memory: 1 page (64 KiB) linear memory; message input lives at 0x400, digest at 0x140.
//   - sha256(msgLen i32) -> i32: computes SHA-256 of memory[0x400 : 0x400+msgLen], stores
//     the 32-byte big-endian digest at 0x140, and returns its leading zero bit count (0..64).
//   - solve(prefixLen i32, difficulty i32, startNonce i32, maxIters i32) -> i32:
//     searches nonces [startNonce, startNonce+maxIters) formatted as ASCII base-10 appended
//     at 0x400+prefixLen, returning the first nonce with leadingZeroBits >= difficulty, or -1.
func powWasmBytes() []byte {
	powWasmOnce.Do(func() {
		powWasmBuf = buildPoWWasm()
	})
	return powWasmBuf
}

// SHA-256 round constants K[0..63] and initial hash values H0[0..7] (FIPS 180-4).
var sha256K = [64]uint32{
	0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
	0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
	0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
	0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
	0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
	0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
	0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
	0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
}

var sha256H0 = [8]uint32{
	0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
	0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
}

type wasmBuf struct{ b []byte }

func (w *wasmBuf) byte(v byte) { w.b = append(w.b, v) }
func (w *wasmBuf) bytes(v ...byte) {
	w.b = append(w.b, v...)
}

func (w *wasmBuf) uleb(v uint32) {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		w.b = append(w.b, b)
		if v == 0 {
			break
		}
	}
}

func (w *wasmBuf) sleb(v int32) {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		done := (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0)
		if !done {
			b |= 0x80
		}
		w.b = append(w.b, b)
		if done {
			break
		}
	}
}

func (w *wasmBuf) str(s string) {
	w.uleb(uint32(len(s)))
	w.b = append(w.b, s...)
}

func (w *wasmBuf) section(id byte, payload []byte) {
	w.byte(id)
	w.uleb(uint32(len(payload)))
	w.b = append(w.b, payload...)
}

// WASM instruction helpers.
const (
	opBlock    = 0x02
	opLoop     = 0x03
	opIf       = 0x04
	opElse     = 0x05
	opEnd      = 0x0b
	opBr       = 0x0c
	opBrIf     = 0x0d
	opReturn   = 0x0f
	opCall     = 0x10
	opLocalGet = 0x20
	opLocalSet = 0x21
	opLocalTee = 0x22
	opI32Load  = 0x28
	opI32Load8 = 0x2d
	opI32Store = 0x36
	opI32Stor8 = 0x3a
	opI32Const = 0x41
	opI32Eqz   = 0x45
	opI32Ne    = 0x47
	opI32LtS   = 0x48
	opI32LtU   = 0x49
	opI32GeS   = 0x4e
	opI32Clz   = 0x67
	opI32Add   = 0x6a
	opI32Sub   = 0x6b
	opI32DivU  = 0x6e
	opI32RemU  = 0x70
	opI32And   = 0x71
	opI32Or    = 0x72
	opI32Xor   = 0x73
	opI32Shl   = 0x74
	opI32ShrU  = 0x76
	opI32Rotr  = 0x78
	typeI32    = 0x7f
	typeVoid   = 0x40
)

func (w *wasmBuf) localGet(idx uint32)  { w.byte(opLocalGet); w.uleb(idx) }
func (w *wasmBuf) localSet(idx uint32)  { w.byte(opLocalSet); w.uleb(idx) }
func (w *wasmBuf) localTee(idx uint32)  { w.byte(opLocalTee); w.uleb(idx) }
func (w *wasmBuf) i32Const(v int32)     { w.byte(opI32Const); w.sleb(v) }
func (w *wasmBuf) load32(offset uint32) { w.byte(opI32Load); w.uleb(2); w.uleb(offset) }
func (w *wasmBuf) load8u(offset uint32) { w.byte(opI32Load8); w.uleb(0); w.uleb(offset) }
func (w *wasmBuf) stor32(offset uint32) { w.byte(opI32Store); w.uleb(2); w.uleb(offset) }
func (w *wasmBuf) stor8(offset uint32)  { w.byte(opI32Stor8); w.uleb(0); w.uleb(offset) }
func (w *wasmBuf) block()               { w.byte(opBlock); w.byte(typeVoid) }
func (w *wasmBuf) loop()                { w.byte(opLoop); w.byte(typeVoid) }
func (w *wasmBuf) br(depth uint32)      { w.byte(opBr); w.uleb(depth) }
func (w *wasmBuf) brIf(depth uint32)    { w.byte(opBrIf); w.uleb(depth) }
func (w *wasmBuf) call(fn uint32)       { w.byte(opCall); w.uleb(fn) }

func (w *wasmBuf) rotrLocal(localIdx uint32, bits int32) {
	w.localGet(localIdx)
	w.i32Const(bits)
	w.byte(opI32Rotr)
}

func buildPoWWasm() []byte {
	const (
		memK       = 0x000
		memH0      = 0x100
		memH       = 0x120
		memDigest  = powWasmDigestOffset // 0x140
		memW       = 0x160
		memScratch = 0x300
		memMsg     = powWasmMsgOffset // 0x400
	)

	var mod wasmBuf
	// Magic + version 1
	mod.bytes(0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00)

	// Type section:
	//   0: (i32) -> (i32)
	//   1: (i32, i32, i32, i32) -> (i32)
	var types wasmBuf
	types.uleb(2)
	types.bytes(0x60, 1, typeI32, 1, typeI32)
	types.bytes(0x60, 4, typeI32, typeI32, typeI32, typeI32, 1, typeI32)
	mod.section(1, types.b)

	// Function section: fn 0 -> type 0 (sha256), fn 1 -> type 1 (solve)
	var funcs wasmBuf
	funcs.uleb(2)
	funcs.uleb(0)
	funcs.uleb(1)
	mod.section(3, funcs.b)

	// Memory section: 1 memory, min 1 page (64 KiB)
	var mems wasmBuf
	mems.uleb(1)
	mems.byte(0x00)
	mems.uleb(1)
	mod.section(5, mems.b)

	// Export section: memory, sha256, solve
	var exports wasmBuf
	exports.uleb(3)
	exports.str("memory")
	exports.byte(0x02)
	exports.uleb(0)
	exports.str("sha256")
	exports.byte(0x00)
	exports.uleb(0)
	exports.str("solve")
	exports.byte(0x00)
	exports.uleb(1)
	mod.section(7, exports.b)

	// Code section: fn 0 (sha256) and fn 1 (solve)
	fn0 := buildSHA256Func(memK, memH0, memH, memDigest, memW, memMsg)
	fn1 := buildSolveFunc(memMsg, memScratch)
	var code wasmBuf
	code.uleb(2)
	code.uleb(uint32(len(fn0)))
	code.b = append(code.b, fn0...)
	code.uleb(uint32(len(fn1)))
	code.b = append(code.b, fn1...)
	mod.section(10, code.b)

	// Data section: active segment at offset 0 containing K[0..63] + H0[0..7]
	constData := make([]byte, 256+32)
	for i, k := range sha256K {
		binary.LittleEndian.PutUint32(constData[i*4:], k)
	}
	for i, h := range sha256H0 {
		binary.LittleEndian.PutUint32(constData[256+i*4:], h)
	}
	var data wasmBuf
	data.uleb(1)
	data.byte(0x00) // active memory 0
	data.i32Const(0)
	data.byte(opEnd)
	data.uleb(uint32(len(constData)))
	data.b = append(data.b, constData...)
	mod.section(11, data.b)

	return mod.b
}

func buildSHA256Func(memK, memH0, memH, memDigest, memW, memMsg uint32) []byte {
	// Parameters & locals:
	//   0: msgLen (param)
	//   1: paddedLen
	//   2: i
	//   3: off
	//   4: limit / tmp
	//   5..12: a, b, c, d, e, f, g, h
	//   13: t1
	//   14: t2
	//   15: s0 / wtmp
	const (
		lMsgLen    = 0
		lPaddedLen = 1
		lI         = 2
		lOff       = 3
		lTmp       = 4
		lA         = 5
		lB         = 6
		lC         = 7
		lD         = 8
		lE         = 9
		lF         = 10
		lG         = 11
		lH         = 12
		lT1        = 13
		lT2        = 14
		lW         = 15
	)
	var b wasmBuf
	// 1 local declaration group: 15 i32 locals (indices 1..15)
	b.uleb(1)
	b.uleb(15)
	b.byte(typeI32)

	// 1. Append 0x80 at memMsg + msgLen
	b.localGet(lMsgLen)
	b.i32Const(0x80)
	b.stor8(memMsg)

	// paddedLen = (msgLen + 72) & -64
	b.localGet(lMsgLen)
	b.i32Const(72)
	b.byte(opI32Add)
	b.i32Const(-64)
	b.byte(opI32And)
	b.localSet(lPaddedLen)

	// Zero padding bytes from msgLen+1 to paddedLen-4 (also zeroes upper 32 bits of bitlen)
	b.localGet(lMsgLen)
	b.i32Const(1)
	b.byte(opI32Add)
	b.localSet(lI)

	b.localGet(lPaddedLen)
	b.i32Const(4)
	b.byte(opI32Sub)
	b.localSet(lTmp) // limit = paddedLen - 4

	b.block()
	b.loop()
	b.localGet(lI)
	b.localGet(lTmp)
	b.byte(opI32GeS)
	b.brIf(1)
	b.localGet(lI)
	b.i32Const(0)
	b.stor8(memMsg)
	b.localGet(lI)
	b.i32Const(1)
	b.byte(opI32Add)
	b.localSet(lI)
	b.br(0)
	b.byte(opEnd) // loop
	b.byte(opEnd) // block

	// Write 32-bit big-endian bit length (msgLen << 3) at memMsg + paddedLen - 4
	b.localGet(lMsgLen)
	b.i32Const(3)
	b.byte(opI32Shl)
	b.localSet(lW) // bitLen

	for shift, delta := range []struct {
		s int32
		d uint32
	}{{24, 0}, {16, 1}, {8, 2}, {0, 3}} {
		_ = shift
		b.localGet(lTmp) // paddedLen - 4
		b.localGet(lW)
		if delta.s > 0 {
			b.i32Const(delta.s)
			b.byte(opI32ShrU)
		}
		b.stor8(memMsg + delta.d)
	}

	// 2. Copy H0[0..7] -> H[0..7]
	for idx := uint32(0); idx < 32; idx += 4 {
		b.i32Const(0)
		b.i32Const(0)
		b.load32(memH0 + idx)
		b.stor32(memH + idx)
	}

	// 3. Process 64-byte blocks: for off = 0; off < paddedLen; off += 64
	b.i32Const(0)
	b.localSet(lOff)
	b.block()
	b.loop()
	b.localGet(lOff)
	b.localGet(lPaddedLen)
	b.byte(opI32GeS)
	b.brIf(1)

	// Load W[0..15] from big-endian bytes in block
	b.i32Const(0)
	b.localSet(lI)
	b.block()
	b.loop()
	b.localGet(lI)
	b.i32Const(64)
	b.byte(opI32GeS)
	b.brIf(1)

	// addr = off + i
	b.localGet(lOff)
	b.localGet(lI)
	b.byte(opI32Add)
	b.localSet(lTmp)

	b.localGet(lI) // store addr offset for memW
	// (b0<<24) | (b1<<16) | (b2<<8) | b3
	b.localGet(lTmp)
	b.load8u(memMsg + 0)
	b.i32Const(24)
	b.byte(opI32Shl)
	b.localGet(lTmp)
	b.load8u(memMsg + 1)
	b.i32Const(16)
	b.byte(opI32Shl)
	b.byte(opI32Or)
	b.localGet(lTmp)
	b.load8u(memMsg + 2)
	b.i32Const(8)
	b.byte(opI32Shl)
	b.byte(opI32Or)
	b.localGet(lTmp)
	b.load8u(memMsg + 3)
	b.byte(opI32Or)
	b.stor32(memW)

	b.localGet(lI)
	b.i32Const(4)
	b.byte(opI32Add)
	b.localSet(lI)
	b.br(0)
	b.byte(opEnd) // loop
	b.byte(opEnd) // block

	// Expand W[16..63]: for i = 64; i < 256; i += 4
	b.i32Const(64)
	b.localSet(lI)
	b.block()
	b.loop()
	b.localGet(lI)
	b.i32Const(256)
	b.byte(opI32GeS)
	b.brIf(1)

	// lW = W[t-15] at memW + i - 60
	b.localGet(lI)
	b.load32(memW - 60)
	b.localSet(lW)
	// s0 = rotr(w15,7) ^ rotr(w15,18) ^ (w15>>>3)
	b.rotrLocal(lW, 7)
	b.rotrLocal(lW, 18)
	b.byte(opI32Xor)
	b.localGet(lW)
	b.i32Const(3)
	b.byte(opI32ShrU)
	b.byte(opI32Xor)
	b.localSet(lT1) // s0

	// lW = W[t-2] at memW + i - 8
	b.localGet(lI)
	b.load32(memW - 8)
	b.localSet(lW)
	// s1 = rotr(w2,17) ^ rotr(w2,19) ^ (w2>>>10)
	b.rotrLocal(lW, 17)
	b.rotrLocal(lW, 19)
	b.byte(opI32Xor)
	b.localGet(lW)
	b.i32Const(10)
	b.byte(opI32ShrU)
	b.byte(opI32Xor)
	b.localSet(lT2) // s1

	// W[t] = W[t-16] + s0 + W[t-7] + s1
	b.localGet(lI)
	b.localGet(lI)
	b.load32(memW - 64)
	b.localGet(lT1)
	b.byte(opI32Add)
	b.localGet(lI)
	b.load32(memW - 28)
	b.byte(opI32Add)
	b.localGet(lT2)
	b.byte(opI32Add)
	b.stor32(memW)

	b.localGet(lI)
	b.i32Const(4)
	b.byte(opI32Add)
	b.localSet(lI)
	b.br(0)
	b.byte(opEnd) // loop
	b.byte(opEnd) // block

	// Load working variables a..h from memH
	for idx := uint32(0); idx < 8; idx++ {
		b.i32Const(0)
		b.load32(memH + idx*4)
		b.localSet(lA + idx)
	}

	// Compression loop: for i = 0; i < 256; i += 4
	b.i32Const(0)
	b.localSet(lI)
	b.block()
	b.loop()
	b.localGet(lI)
	b.i32Const(256)
	b.byte(opI32GeS)
	b.brIf(1)

	// t1 = h + (rotr(e,6)^rotr(e,11)^rotr(e,25)) + ((e&f)^((e^-1)&g)) + K[i] + W[i]
	b.localGet(lH)
	b.rotrLocal(lE, 6)
	b.rotrLocal(lE, 11)
	b.byte(opI32Xor)
	b.rotrLocal(lE, 25)
	b.byte(opI32Xor)
	b.byte(opI32Add)
	// ch
	b.localGet(lE)
	b.localGet(lF)
	b.byte(opI32And)
	b.localGet(lE)
	b.i32Const(-1)
	b.byte(opI32Xor)
	b.localGet(lG)
	b.byte(opI32And)
	b.byte(opI32Xor)
	b.byte(opI32Add)
	// K[i] + W[i]
	b.localGet(lI)
	b.load32(memK)
	b.byte(opI32Add)
	b.localGet(lI)
	b.load32(memW)
	b.byte(opI32Add)
	b.localSet(lT1)

	// t2 = (rotr(a,2)^rotr(a,13)^rotr(a,22)) + ((a&b)^(a&c)^(b&c))
	b.rotrLocal(lA, 2)
	b.rotrLocal(lA, 13)
	b.byte(opI32Xor)
	b.rotrLocal(lA, 22)
	b.byte(opI32Xor)
	// maj
	b.localGet(lA)
	b.localGet(lB)
	b.byte(opI32And)
	b.localGet(lA)
	b.localGet(lC)
	b.byte(opI32And)
	b.byte(opI32Xor)
	b.localGet(lB)
	b.localGet(lC)
	b.byte(opI32And)
	b.byte(opI32Xor)
	b.byte(opI32Add)
	b.localSet(lT2)

	// Rotate state: h=g, g=f, f=e, e=d+t1, d=c, c=b, b=a, a=t1+t2
	b.localGet(lG)
	b.localSet(lH)
	b.localGet(lF)
	b.localSet(lG)
	b.localGet(lE)
	b.localSet(lF)
	b.localGet(lD)
	b.localGet(lT1)
	b.byte(opI32Add)
	b.localSet(lE)
	b.localGet(lC)
	b.localSet(lD)
	b.localGet(lB)
	b.localSet(lC)
	b.localGet(lA)
	b.localSet(lB)
	b.localGet(lT1)
	b.localGet(lT2)
	b.byte(opI32Add)
	b.localSet(lA)

	b.localGet(lI)
	b.i32Const(4)
	b.byte(opI32Add)
	b.localSet(lI)
	b.br(0)
	b.byte(opEnd) // loop
	b.byte(opEnd) // block

	// Add a..h into memH
	for idx := uint32(0); idx < 8; idx++ {
		b.i32Const(0)
		b.i32Const(0)
		b.load32(memH + idx*4)
		b.localGet(lA + idx)
		b.byte(opI32Add)
		b.stor32(memH + idx*4)
	}

	b.localGet(lOff)
	b.i32Const(64)
	b.byte(opI32Add)
	b.localSet(lOff)
	b.br(0)
	b.byte(opEnd) // block loop
	b.byte(opEnd) // block outer

	// 4. Write big-endian 32-byte digest to memDigest
	for idx := uint32(0); idx < 8; idx++ {
		b.i32Const(0)
		b.load32(memH + idx*4)
		b.localSet(lW)
		for _, sd := range []struct {
			s int32
			d uint32
		}{{24, 0}, {16, 1}, {8, 2}, {0, 3}} {
			b.i32Const(0)
			b.localGet(lW)
			if sd.s > 0 {
				b.i32Const(sd.s)
				b.byte(opI32ShrU)
			}
			b.stor8(memDigest + idx*4 + sd.d)
		}
	}

	// 5. Return leading zero bits of H[0..1] (0..64)
	b.i32Const(0)
	b.load32(memH)
	b.localTee(lW)
	b.byte(opIf)
	b.byte(typeI32)
	b.localGet(lW)
	b.byte(opI32Clz)
	b.byte(opElse)
	b.i32Const(32)
	b.i32Const(0)
	b.load32(memH + 4)
	b.byte(opI32Clz)
	b.byte(opI32Add)
	b.byte(opEnd)

	b.byte(opEnd) // end function
	return b.b
}

func buildSolveFunc(memMsg, memScratch uint32) []byte {
	// Parameters:
	//   0: prefixLen
	//   1: difficulty
	//   2: startNonce
	//   3: maxIters
	// Locals:
	//   4: iter
	//   5: nonce
	//   6: tmp
	//   7: nlen
	//   8: k
	const (
		pPrefixLen  = 0
		pDifficulty = 1
		pStartNonce = 2
		pMaxIters   = 3
		lIter       = 4
		lNonce      = 5
		lTmp        = 6
		lNLen       = 7
		lK          = 8
	)
	var b wasmBuf
	b.uleb(1)
	b.uleb(5)
	b.byte(typeI32)

	// Guard: prefixLen < 0 || prefixLen > 768 || maxIters <= 0 -> return -1
	b.localGet(pPrefixLen)
	b.i32Const(0)
	b.byte(opI32LtS)
	b.byte(opIf)
	b.byte(typeVoid)
	b.i32Const(-1)
	b.byte(opReturn)
	b.byte(opEnd)

	b.localGet(pPrefixLen)
	b.i32Const(768)
	b.byte(opI32GeS)
	b.byte(opIf)
	b.byte(typeVoid)
	b.i32Const(-1)
	b.byte(opReturn)
	b.byte(opEnd)

	// Main search loop: for iter = 0; iter < maxIters; iter++
	b.i32Const(0)
	b.localSet(lIter)
	b.block()
	b.loop()
	b.localGet(lIter)
	b.localGet(pMaxIters)
	b.byte(opI32GeS)
	b.brIf(1)

	b.localGet(pStartNonce)
	b.localGet(lIter)
	b.byte(opI32Add)
	b.localTee(lNonce)
	b.byte(opI32Eqz)
	b.byte(opIf)
	b.byte(typeVoid)
	// nonce == 0 -> write '0', nlen = 1
	b.localGet(pPrefixLen)
	b.i32Const('0')
	b.stor8(memMsg)
	b.i32Const(1)
	b.localSet(lNLen)
	b.byte(opElse)
	// Format unsigned decimal digits reversed into memScratch
	b.localGet(lNonce)
	b.localSet(lTmp)
	b.i32Const(0)
	b.localSet(lNLen)
	b.block()
	b.loop()
	b.localGet(lTmp)
	b.byte(opI32Eqz)
	b.brIf(1)
	b.localGet(lNLen)
	b.localGet(lTmp)
	b.i32Const(10)
	b.byte(opI32RemU)
	b.i32Const('0')
	b.byte(opI32Add)
	b.stor8(memScratch)
	b.localGet(lTmp)
	b.i32Const(10)
	b.byte(opI32DivU)
	b.localSet(lTmp)
	b.localGet(lNLen)
	b.i32Const(1)
	b.byte(opI32Add)
	b.localSet(lNLen)
	b.br(0)
	b.byte(opEnd)
	b.byte(opEnd)
	// Reverse copy from memScratch into memMsg + prefixLen
	b.i32Const(0)
	b.localSet(lK)
	b.block()
	b.loop()
	b.localGet(lK)
	b.localGet(lNLen)
	b.byte(opI32GeS)
	b.brIf(1)
	b.localGet(pPrefixLen)
	b.localGet(lK)
	b.byte(opI32Add)
	b.localGet(lNLen)
	b.i32Const(1)
	b.byte(opI32Sub)
	b.localGet(lK)
	b.byte(opI32Sub)
	b.load8u(memScratch)
	b.stor8(memMsg)
	b.localGet(lK)
	b.i32Const(1)
	b.byte(opI32Add)
	b.localSet(lK)
	b.br(0)
	b.byte(opEnd)
	b.byte(opEnd)
	b.byte(opEnd) // end if/else

	// Call sha256(prefixLen + nlen)
	b.localGet(pPrefixLen)
	b.localGet(lNLen)
	b.byte(opI32Add)
	b.call(0)
	b.localGet(pDifficulty)
	b.byte(opI32GeS)
	b.byte(opIf)
	b.byte(typeVoid)
	b.localGet(lNonce)
	b.byte(opReturn)
	b.byte(opEnd)

	b.localGet(lIter)
	b.i32Const(1)
	b.byte(opI32Add)
	b.localSet(lIter)
	b.br(0)
	b.byte(opEnd) // loop
	b.byte(opEnd) // block

	b.i32Const(-1)
	b.byte(opEnd) // end function
	return b.b
}
