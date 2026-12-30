package advancedissuer

import (
	"context"
)

type memoryRecorder struct{ issuances []Issuance }

func (recorder *memoryRecorder) RecordIssuance(_ context.Context, issuance Issuance) error {
	recorder.issuances = append(recorder.issuances, issuance)
	return nil
}
func (*memoryRecorder) RecordTrustBinding(context.Context, TrustBinding) error { return nil }
func (*memoryRecorder) LookupTrustBinding(context.Context, string, string) (TrustBinding, error) {
	return TrustBinding{}, ErrTrustBindingMissing
}
