package rc

import (
	"context"
	"errors"
	"math"
)

func addFileSize(total, size int64) (int64, error) {
	if size < 0 {
		return 0, errors.New("negative file size")
	}
	if size > math.MaxInt64-total {
		return 0, errors.New("total file size exceeds int64 limit")
	}
	return total + size, nil
}

type inventoryTotals struct {
	count, bytes int64
}

func (s *inventoryTotals) add(entry Entry) error {
	if entry.IsDir {
		return nil
	}
	total, err := addFileSize(s.bytes, entry.Size)
	if err != nil {
		return err
	}
	s.bytes = total
	s.count++
	return nil
}

// DirectorySize sums matching files without storing or sorting the entire tree.
func DirectorySize(ctx context.Context, e Endpoint, depth int, f Filter) (count, total int64, err error) {
	var s inventoryTotals
	if err := walkListing(ctx, e, true, depth, f, s.add); err != nil {
		return 0, 0, err
	}
	return s.count, s.bytes, nil
}

// InventorySize counts regular file entries and sums their sizes exactly.
// Directories do not contribute; an unrepresentable total returns no partial result.
func InventorySize(entries []Entry) (count, total int64, err error) {
	var s inventoryTotals
	for _, entry := range entries {
		if err := s.add(entry); err != nil {
			return 0, 0, err
		}
	}
	return s.count, s.bytes, nil
}

func validatePlannedBytes(actions []Action) error {
	var total int64
	for _, action := range actions {
		if (action.Kind == "copy" || action.Kind == "skip") && action.Source != nil {
			var err error
			total, err = addFileSize(total, action.Source.Size)
			if err != nil {
				return err
			}
		}
	}
	return nil
}
