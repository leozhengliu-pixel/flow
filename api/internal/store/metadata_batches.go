package store

import "slices"

// VisitMetadataBatches keeps related keys together. A visitor must leave
// its input unapplied when returning ErrMetadataPageBudget.
func VisitMetadataBatches[T any](items []T, stride int, visit func([]T) error) error {
	if stride != 1 && stride != 2 || len(items)%stride != 0 {
		return ErrMetadataRecordQuery
	}
	for batch := range slices.Chunk(items, MetadataRecordBatchMaxKeys) {
		err := visit(batch)
		if err == ErrMetadataPageBudget && len(batch) > stride {
			mid := len(batch) / stride / 2 * stride
			if err = VisitMetadataBatches(batch[:mid], stride, visit); err == nil {
				err = VisitMetadataBatches(batch[mid:], stride, visit)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}
