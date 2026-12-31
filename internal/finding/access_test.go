package finding

import (
	"context"
	"errors"
	"strings"
	"testing"

	"jellyscale/internal/people"
)

func TestResolveAccessFailsClosedWithoutViewer(t *testing.T) {
	if _, err := resolveAccess(context.Background(), nil, Viewer{}); !errors.Is(err, people.NotSignedIn) {
		t.Fatalf("resolveAccess(empty) = %v, want NotSignedIn", err)
	}
}

func TestReviewCursorRoundTripAndValidation(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	encoded := encodeReviewCursor(reviewCursor{Order: 42, Reason: ReasonNewVersion, ID: id})
	got, err := decodeReviewCursor(encoded)
	if err != nil {
		t.Fatalf("decodeReviewCursor: %v", err)
	}
	if got.Order != 42 || got.Reason != ReasonNewVersion || got.ID != id {
		t.Fatalf("decodeReviewCursor = %+v, want {42 %q %q}", got, ReasonNewVersion, id)
	}
	for _, bad := range []string{
		"not-base64!!!",
		strings.Repeat("a", maxReviewCursor+1),
		"e30", // {} missing valid uuid
	} {
		if _, err := decodeReviewCursor(bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("decodeReviewCursor(%q) = %v, want ErrInvalid", bad, err)
		}
	}
}

func TestApprovalManagementInputValidation(t *testing.T) {
	ctx := context.Background()
	const pid = "22222222-2222-4222-8222-222222222222"
	const tid = "33333333-3333-4333-8333-333333333333"

	if _, err := ListApprovals(ctx, nil, nil, people.Viewer{}, pid, "maybe", "", 10); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ListApprovals invalid decision = %v, want ErrInvalid", err)
	}
	if _, err := ListApprovals(ctx, nil, nil, people.Viewer{}, pid, "", "", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ListApprovals limit 0 = %v, want ErrInvalid", err)
	}
	if _, err := ListUnreviewed(ctx, nil, nil, people.Viewer{}, pid, "trailer", "", 10); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ListUnreviewed invalid kind = %v, want ErrInvalid", err)
	}
	if _, err := SetApprovals(ctx, nil, nil, people.Viewer{}, pid, nil, people.DecisionApprove); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetApprovals empty = %v, want ErrInvalid", err)
	}
	if _, err := SetApprovals(ctx, nil, nil, people.Viewer{}, pid, []string{tid}, "deny"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetApprovals invalid decision = %v, want ErrInvalid", err)
	}
	if _, err := SetApprovals(ctx, nil, nil, people.Viewer{}, pid, []string{"not-a-uuid"}, people.DecisionApprove); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetApprovals malformed id = %v, want ErrInvalid", err)
	}
	if _, err := RevokeApprovals(ctx, nil, nil, people.Viewer{}, pid, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("RevokeApprovals empty = %v, want ErrInvalid", err)
	}
	tooMany := make([]string, MaxApprovalBatch+1)
	for i := range tooMany {
		tooMany[i] = tid
	}
	if _, err := RevokeApprovals(ctx, nil, nil, people.Viewer{}, pid, tooMany); !errors.Is(err, ErrInvalid) {
		t.Fatalf("RevokeApprovals over batch = %v, want ErrInvalid", err)
	}
}
