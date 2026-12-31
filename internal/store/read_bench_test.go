package store

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"golang.org/x/sys/unix"
)

// Repeated small reads model faults inside the same logical block. A sequential
// scan across distinct blocks shows the cost of loading and verifying misses.
func BenchmarkRead(b *testing.B) {
	for _, codec := range []string{"raw", "zstd"} {
		b.Run(codec, func(b *testing.B) {
			for _, size := range []int{4096, 8 * BlockSize} {
				name := "random-4k"
				if size > BlockSize {
					name = "sequential-1m"
				}
				b.Run(name, func(b *testing.B) {
					const count = 64
					dir := b.TempDir() + "/db"
					must(b, Init(dir))
					s, err := Open(dir, 3*BlockSize)
					must(b, err)
					defer s.Close()
					n, err := s.Create(Root, "data", unix.S_IFREG|0600, "")
					must(b, err)
					r := rand.NewChaCha8([32]byte{41})
					part := make([]byte, BlockSize/4)
					for i := range count {
						_, err = r.Read(part)
						must(b, err)
						must(b, s.Write(n.ID, bytes.Repeat(part, 4), int64(i*BlockSize)))
					}
					if codec == "zstd" {
						report, err := s.Scan(b.Context(), immediate(), ScanOptions{})
						must(b, err)
						if report.Compressed != count {
							b.Fatal(report)
						}
					}
					buf := make([]byte, size)
					b.SetBytes(int64(size))
					b.ReportAllocs()
					next := 0
					for b.Loop() {
						got, err := s.Read(n.ID, buf, int64(next))
						if err != nil || got != len(buf) {
							b.Fatal(got, err)
						}
						if size == 4096 {
							next = (next + 13*size) % BlockSize
						} else {
							next = (next + size) % (count * BlockSize)
						}
					}
				})
			}
		})
	}
}
