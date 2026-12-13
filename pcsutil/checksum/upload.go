package checksum

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// SumUploadWithContext calculates the three digests required by precreate
// in one sequential pass. Publish them together only for an unchanged file.
func (lfc *LocalFileChecksum) SumUploadWithContext(ctx context.Context, blockSize int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if blockSize <= 0 {
		return fmt.Errorf("invalid block size: %d", blockSize)
	}
	if err := lfc.checkSnapshot(); err != nil {
		return err
	}
	lfc.fix()
	sum, prefix, blocks, err := lfc.readUploadDigests(ctx, blockSize)
	if err != nil {
		return err
	}
	if err := lfc.checkSnapshot(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	lfc.MD5, lfc.SliceMD5, lfc.BlocksList = sum, prefix, blocks
	return nil
}

func (lfc *LocalFileChecksum) readUploadDigests(ctx context.Context, blockSize int64) (sum, prefix []byte, blocks []string, err error) {
	if _, err = lfc.file.Seek(0, io.SeekStart); err != nil {
		return
	}
	defer func() {
		if _, seekErr := lfc.file.Seek(0, io.SeekStart); seekErr != nil {
			err = errors.Join(err, seekErr)
		}
	}()

	whole := md5.New()
	prefixEnd := min(lfc.Length, int64(lfc.sliceSize))
	if lfc.Length == 0 {
		return whole.Sum(nil), whole.Sum(nil), nil, nil
	}
	count := (lfc.Length-1)/blockSize + 1
	if count > int64(int(^uint(0)>>1)) {
		return nil, nil, nil, fmt.Errorf("too many checksum blocks: %d", count)
	}
	blocks = make([]string, 0, min(count, 4096))
	buf := make([]byte, min(lfc.Length, uploadReadSize))
	var other []byte
	var chunks chan []byte
	if count > 1 {
		other = make([]byte, len(buf))
		chunks = make(chan []byte)
		done := make(chan struct{})
		// The unbuffered handoff guarantees the previous buffer is free
		// before it is reused. Both hashers only read the current buffer.
		go func() {
			defer close(done)
			block := md5.New()
			left := blockSize
			for p := range chunks {
				for len(p) > 0 {
					n := min(left, int64(len(p)))
					block.Write(p[:n])
					p = p[n:]
					left -= n
					if left == 0 {
						blocks = append(blocks, hex.EncodeToString(block.Sum(nil)))
						block.Reset()
						left = blockSize
					}
				}
			}
			if left != blockSize {
				blocks = append(blocks, hex.EncodeToString(block.Sum(nil)))
			}
		}()
		defer func() { close(chunks); <-done }()
	}
	for off := int64(0); off < lfc.Length; {
		if err = ctx.Err(); err != nil {
			return
		}
		p := buf[:min(int64(len(buf)), lfc.Length-off)]
		if _, err = io.ReadFull(lfc.file, p); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return
		}
		if chunks != nil {
			chunks <- p
			buf, other = other, buf
		}
		end := off + int64(len(p))
		if off < prefixEnd && end >= prefixEnd {
			whole.Write(p[:prefixEnd-off])
			prefix = whole.Sum(nil)
			p = p[prefixEnd-off:]
		}
		whole.Write(p)
		off = end
	}
	sum = whole.Sum(nil)
	if count == 1 {
		blocks = append(blocks, hex.EncodeToString(sum))
	}
	return
}
