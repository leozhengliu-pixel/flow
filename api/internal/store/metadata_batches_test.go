package store

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestMetadataBatchRefusals(t *testing.T) {
	for _, refusal := range []error{ErrDatabaseUnavailable, ErrConcurrentWrite, ErrAuthForbidden, ErrMetadataWorkBudget, errMetadataWorkContended, context.Canceled, errors.Join(ErrMetadataPageBudget, ErrAuthForbidden)} {
		calls := 0
		err := VisitMetadataBatches([]int{1, 2}, 1, func([]int) error {
			calls++
			return refusal
		})
		if calls != 1 || err != refusal {
			t.Fatalf("%v: %d calls, returned %v", refusal, calls, err)
		}
	}
	for _, stride := range []int{1, 2} {
		items := make([]int, MetadataRecordBatchMaxKeys+stride)
		for i := range items {
			items[i] = i
		}
		var attempts, applied []int
		err := VisitMetadataBatches(items, stride, func(batch []int) error {
			attempts = append(attempts, len(batch))
			if len(batch) > stride || batch[0] == 2*stride {
				return ErrMetadataPageBudget
			}
			applied = append(applied, batch...)
			return nil
		})
		if err != ErrMetadataPageBudget || !slices.Equal(applied, items[:2*stride]) || attempts[0] != MetadataRecordBatchMaxKeys || attempts[len(attempts)-1] != stride {
			t.Fatalf("stride %d: attempts %v applied %v err %v", stride, attempts, applied, err)
		}
	}
}
