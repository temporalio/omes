package scenarios

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/scenarios/collectionpb"
	commonpb "go.temporal.io/api/common/v1"
	failurepb "go.temporal.io/api/failure/v1"
)

func TestStandaloneActivityCollectionOutcomes(t *testing.T) {
	items := []*collectionpb.ActivityCollectionItem{
		{ActivityId: "first"},
		{ActivityId: "second"},
	}
	result := &collectionpb.ActivityCollectionOutcome{
		ActivityId: "first",
		Outcome:    &collectionpb.ActivityCollectionOutcome_Result{Result: &commonpb.Payloads{}},
	}
	failed := &collectionpb.ActivityCollectionOutcome{
		ActivityId: "second",
		Outcome:    &collectionpb.ActivityCollectionOutcome_Failure{Failure: &failurepb.Failure{Message: "failed"}},
	}
	successes, failures, err := countCollectionOutcomes(items, []*collectionpb.ActivityCollectionOutcome{result, failed})
	require.EqualValues(t, 1, successes)
	require.EqualValues(t, 1, failures)
	require.ErrorContains(t, err, "second")

	_, _, err = countCollectionOutcomes(items, []*collectionpb.ActivityCollectionOutcome{result, result})
	require.ErrorContains(t, err, "duplicate")
	_, _, err = countCollectionOutcomes(items, []*collectionpb.ActivityCollectionOutcome{result})
	require.ErrorContains(t, err, "missing")
}
