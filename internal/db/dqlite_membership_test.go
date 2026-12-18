package db

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	dqliteClient "github.com/canonical/go-dqlite/v3/client"
	"github.com/stretchr/testify/require"
)

// fakeDqliteRemove queues up errors for the raw Remove RPC and counts the
// attempts; the restore function puts the real call back.
func fakeDqliteRemove(t *testing.T, errs ...error) (attempts *int, restore func()) {
	t.Helper()

	original := dqliteRemoveFunc
	calls := 0
	dqliteRemoveFunc = func(ctx context.Context, leader *dqliteClient.Client, id uint64) error {
		calls++

		if calls <= len(errs) {
			return errs[calls-1]
		}

		return nil
	}

	return &calls, func() { dqliteRemoveFunc = original }
}

// nilLeaderFunc hands out nil leader clients; the RPC seam ignores them.
func nilLeaderFunc() func(context.Context) (*dqliteClient.Client, error) {
	return func(context.Context) (*dqliteClient.Client, error) {
		return nil, nil
	}
}

// TestRemoveDqliteMemberRetriesTransientFailures checks that a removal races
// with a join or another removal: the leader is briefly unreachable, and the
// eviction must ride that out instead of failing half-way through.
func TestRemoveDqliteMemberRetriesTransientFailures(t *testing.T) {
	// Election churn (no leader), a dropped connection and a timed out call.
	transientErrs := []error{
		errors.New("no available dqlite leader server found"),
		io.EOF,
		fmt.Errorf("call remove (budget 5s): %w", context.DeadlineExceeded),
	}

	attempts, restore := fakeDqliteRemove(t, transientErrs...)
	defer restore()

	err := RemoveDqliteMember(context.Background(), nilLeaderFunc(), 42)
	require.NoError(t, err)
	require.Equal(t, len(transientErrs)+1, *attempts)
}

// TestRemoveDqliteMemberTreatsMissingMemberAsSuccess checks that a
// concurrent eviction (e.g. another member removing the same node) does not
// fail the removal: libdqlite answers "server ID is not valid".
func TestRemoveDqliteMemberTreatsMissingMemberAsSuccess(t *testing.T) {
	attempts, restore := fakeDqliteRemove(t, errors.New("server ID is not valid (1)"))
	defer restore()

	err := RemoveDqliteMember(context.Background(), nilLeaderFunc(), 42)
	require.NoError(t, err)
	require.Equal(t, 1, *attempts)
}

// TestRemoveDqliteMemberFailsFastOnPermanentError checks that an error which
// is neither transient nor "member gone" surfaces immediately.
func TestRemoveDqliteMemberFailsFastOnPermanentError(t *testing.T) {
	attempts, restore := fakeDqliteRemove(t, errors.New("call remove (budget 5s): some permanent failure"))
	defer restore()

	err := RemoveDqliteMember(context.Background(), nilLeaderFunc(), 42)
	require.ErrorContains(t, err, "some permanent failure")
	require.Equal(t, 1, *attempts)
}

// TestRemoveDqliteMemberGivesUpAfterMaxAttempts checks that a persistently
// transient error is not retried forever.
func TestRemoveDqliteMemberGivesUpAfterMaxAttempts(t *testing.T) {
	attempts, restore := fakeDqliteRemove(t,
		errors.New("no available dqlite leader server found"),
		errors.New("no available dqlite leader server found"),
		errors.New("no available dqlite leader server found"),
		errors.New("no available dqlite leader server found"),
		errors.New("no available dqlite leader server found"),
		errors.New("no available dqlite leader server found"),
		errors.New("no available dqlite leader server found"),
	)
	defer restore()

	err := RemoveDqliteMember(context.Background(), nilLeaderFunc(), 42)
	require.ErrorContains(t, err, "no available dqlite leader server found")
	require.Equal(t, dqliteRemoveMaxAttempts, *attempts)
}

// TestRemoveDqliteMemberRetriesConcurrentConfigurationChange covers the incident trigger:
// a join racing the eviction keeps the raft configuration in flux, and libdqlite refuses
// the Remove until it settles.
func TestRemoveDqliteMemberRetriesConcurrentConfigurationChange(t *testing.T) {
	attempts, restore := fakeDqliteRemove(t,
		errors.New("a configuration change is already in progress (5)"),
		errors.New("a configuration change is already in progress (5)"),
	)
	defer restore()

	err := RemoveDqliteMember(context.Background(), nilLeaderFunc(), 42)
	require.NoError(t, err)
	require.Equal(t, 3, *attempts)
}

// TestRemoveDqliteMemberResolvesLeaderOnEveryAttempt covers leadership moving between
// resolving the leader and the Remove RPC: the next attempt must re-resolve it.
func TestRemoveDqliteMemberResolvesLeaderOnEveryAttempt(t *testing.T) {
	resolutions := 0
	leaderFunc := func(context.Context) (*dqliteClient.Client, error) {
		resolutions++
		return nil, nil
	}

	attempts, restore := fakeDqliteRemove(t, errors.New("server is not the leader"))
	defer restore()

	err := RemoveDqliteMember(context.Background(), leaderFunc, 42)
	require.NoError(t, err)
	require.Equal(t, 2, *attempts)
	require.Equal(t, 2, resolutions)
}
