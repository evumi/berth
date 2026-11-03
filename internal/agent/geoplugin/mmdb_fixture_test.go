package geoplugin

// A minimal hand-built MMDB file, byte-encoded directly against the MaxMind DB binary
// format, so tests can exercise download()/load() without the real multi-MiB pinned
// DB-IP archive (BERTH_GEO_TEST_DB_GZ, normally skipped in CI).
//
// Layout: a 1-node search tree (both records "not found", so every lookup falls through
// cleanly) + a 16-byte zero data-section separator + an empty data section + the metadata
// marker + a metadata map encoding the minimum fields maxminddb.Reader.Verify requires
// (binary_format_major_version=2, binary_format_minor_version=0, a non-empty database_type,
// a non-empty description, ip_version=4, node_count=1, record_size=24).
//
// Verified against github.com/oschwald/maxminddb-golang/v2 (both Open and Verify succeed)
// in a throwaway scratch program before adding it here.

type mmdbEncoder struct{ buf []byte }

// Kind numbers from internal/decoder.Kind: non-extended kinds (<8) encode directly in the
// control byte's top 3 bits; extended kinds (>=8) use top-3-bits 0 plus one more byte
// holding (kind-7).
func (e *mmdbEncoder) ctrl(kind byte, size int) {
	if kind < 8 {
		e.buf = append(e.buf, (kind<<5)|byte(size))
	} else {
		e.buf = append(e.buf, byte(size), kind-7)
	}
}
func (e *mmdbEncoder) str(s string) {
	e.ctrl(2, len(s)) // KindString
	e.buf = append(e.buf, s...)
}
func (e *mmdbEncoder) u32(v uint32) {
	b := []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
	i := 0
	for i < len(b)-1 && b[i] == 0 { // minimal big-endian encoding; a true zero keeps one 0-length representation
		i++
	}
	if v == 0 {
		e.ctrl(6, 0) // KindUint32, size 0 means value 0
		return
	}
	e.ctrl(6, len(b)-i)
	e.buf = append(e.buf, b[i:]...)
}
func (e *mmdbEncoder) mapHeader(pairs int)   { e.ctrl(7, pairs) }  // KindMap
func (e *mmdbEncoder) sliceHeader(items int) { e.ctrl(11, items) } // KindSlice (extended)

// tinyValidMMDB returns a complete, Verify()-passing MMDB file with no real geo data: every
// lookup falls through to "not found", which is exactly what geoplugin.Country already
// treats as "no match".
func tinyValidMMDB() []byte {
	e := &mmdbEncoder{}
	e.mapHeader(9)
	e.str("description")
	e.mapHeader(1)
	e.str("en")
	e.str("test")
	e.str("database_type")
	e.str("Test")
	e.str("languages")
	e.sliceHeader(0)
	e.str("binary_format_major_version")
	e.u32(2)
	e.str("binary_format_minor_version")
	e.u32(0)
	e.str("build_epoch")
	e.u32(0)
	e.str("ip_version")
	e.u32(4)
	e.str("node_count")
	e.u32(1)
	e.str("record_size")
	e.u32(24)

	tree := []byte{0, 0, 1, 0, 0, 1} // one node, two 24-bit records, both "not found" (==node_count)
	sep := make([]byte, 16)          // data section separator, must be all zero
	marker := []byte("\xAB\xCD\xEFMaxMind.com")
	buf := append([]byte{}, tree...)
	buf = append(buf, sep...)
	// no actual data section: the tree references none
	buf = append(buf, marker...)
	buf = append(buf, e.buf...)
	return buf
}
