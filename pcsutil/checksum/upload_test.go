package checksum

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestUploadDigestsMatchIndependentHashes(t *testing.T) {
	for _, tc := range []struct{ length, prefix, block int }{
		{0, 4, 8}, {1, 4, 8}, {4, 4, 8}, {8, 4, 8}, {9, 4, 8},
		{33, 37, 1}, {1<<20 + 13, 512<<10 + 1, 310003},
		{8 << 20, 256 << 10, 4 << 20}, {9<<20 + 11, 256 << 10, 4 << 20},
	} {
		t.Run(fmt.Sprint(tc.length), func(t *testing.T) {
			data := make([]byte, tc.length)
			for i := range data {
				data[i] = byte(i*13 + i/113)
			}
			path := filepath.Join(t.TempDir(), "data")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			local := NewLocalFileChecksum(path, tc.prefix)
			if err := local.OpenPath(); err != nil {
				t.Fatal(err)
			}
			defer local.Close()
			before := md5.Sum(data[:min(tc.prefix, tc.length)])
			whole := md5.Sum(data)
			var blocks []string
			for i := 0; i < len(data); i += tc.block {
				h := md5.Sum(data[i:min(i+tc.block, len(data))])
				blocks = append(blocks, hex.EncodeToString(h[:]))
			}
			if err := local.SumUploadWithContext(context.Background(), int64(tc.block)); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(local.MD5, whole[:]) || !bytes.Equal(local.SliceMD5, before[:]) || !slices.Equal(blocks, local.BlocksList) {
				t.Fatalf("digests differ: whole=%x slice=%x blocks=%v", local.MD5, local.SliceMD5, local.BlocksList)
			}
			if off, err := local.GetFile().Seek(0, io.SeekCurrent); err != nil || off != 0 {
				t.Fatalf("offset=%d err=%v", off, err)
			}
		})
	}
}

func TestUploadDigestsKeepPreviousOnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(path, []byte("upload data"), 0600); err != nil {
		t.Fatal(err)
	}
	local := NewLocalFileChecksum(path, 4)
	if err := local.OpenPath(); err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	local.MD5, local.SliceMD5, local.BlocksList = []byte("whole"), []byte("prefix"), []string{"block"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := local.SumUploadWithContext(ctx, 3); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := local.SumUploadWithContext(context.Background(), 0); err == nil {
		t.Fatal("accepted zero block size")
	}
	if err := os.Truncate(path, 2); err != nil {
		t.Fatal(err)
	}
	if err := local.SumUploadWithContext(context.Background(), 3); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if string(local.MD5) != "whole" || string(local.SliceMD5) != "prefix" || !slices.Equal(local.BlocksList, []string{"block"}) {
		t.Fatal("failed calculation replaced previous snapshot")
	}
}

func BenchmarkUploadDigests(b *testing.B) {
	const size = 64 << 20
	path := filepath.Join(b.TempDir(), "data")
	if err := os.WriteFile(path, make([]byte, size), 0600); err != nil {
		b.Fatal(err)
	}
	for _, mode := range []string{"two-pass", "one-pass"} {
		b.Run(mode, func(b *testing.B) {
			b.SetBytes(size)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				local := NewLocalFileChecksum(path, 256<<10)
				if err := local.OpenPath(); err != nil {
					b.Fatal(err)
				}
				if mode == "two-pass" {
					if err := local.Sum(CHECKSUM_MD5 | CHECKSUM_SLICE_MD5); err != nil {
						b.Fatal(err)
					}
					if err := local.CalculateChunkedSum(4 << 20); err != nil {
						b.Fatal(err)
					}
				} else if err := local.SumUploadWithContext(context.Background(), 4<<20); err != nil {
					b.Fatal(err)
				}
				if err := local.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
