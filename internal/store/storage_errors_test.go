package store

import (
	"errors"
	"fmt"
	"testing"
)

func TestIsDuplicateCreate(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "conflict", err: ErrConflict, want: true},
		{name: "wrapped conflict", err: fmt.Errorf("%w: the record conflicts with a stored one", ErrConflict), want: true},
		{name: "fenced write", err: FencedErrorf("controller epoch fence does not match")},
		{name: "failed precondition", err: PreconditionFailedErrorf("dataset changed")},
		{name: "constraint wording", err: errors.New("UNIQUE constraint failed: records.id")},
		{name: "not found", err: ErrNotFound},
		{name: "nil", err: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsDuplicateCreate(tc.err); got != tc.want {
				t.Fatalf("IsDuplicateCreate(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
