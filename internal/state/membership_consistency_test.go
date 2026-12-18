package state_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	dqliteclient "github.com/canonical/go-dqlite/v3/client"
	"github.com/stretchr/testify/require"

	internalState "github.com/canonical/microcluster/v4/internal/state"
	"github.com/canonical/microcluster/v4/microcluster"
	"github.com/canonical/microcluster/v4/microcluster/types"
)

var nextPort atomic.Int64

// withBootstrappedCluster boots a real microcluster daemon in-process and
// bootstraps a single-member dqlite cluster, then hands the daemon's state to
// f. There is no shorter pure-Go path to a real dqlite cluster, so the tests
// below run the same daemon code as production.
func withBootstrappedCluster(t *testing.T, f func(ctx context.Context, s types.State, selfAddress string)) {
	t.Helper()

	handler := slog.NewTextHandler(io.Discard, nil)
	logger := slog.New(handler)

	m, err := microcluster.App(microcluster.Args{StateDir: t.TempDir(), LogHandler: handler})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(types.ContextWithLogger(context.Background(), logger))
	defer cancel()

	address := fmt.Sprintf("127.0.0.1:%d", 24000+int(nextPort.Add(1)))

	stateCh := make(chan types.State, 1)
	hooks := &types.Hooks{
		PostBootstrap: func(ctx context.Context, s types.State, initConfig map[string]string) error {
			stateCh <- s

			return nil
		},
	}

	runErr := make(chan error, 1)
	go func() {
		runErr <- m.Start(ctx, microcluster.DaemonArgs{Version: "0", Hooks: hooks, ShutdownSignals: []os.Signal{}})
	}()

	require.NoError(t, m.Ready(ctx))
	require.NoError(t, m.NewCluster(ctx, "n0", address, nil))

	select {
	case s := <-stateCh:
		f(ctx, s, address)
	case <-time.After(60 * time.Second):
		t.Fatal("timed out waiting for the bootstrap to finish")
	}

	cancel()

	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-time.After(60 * time.Second):
		t.Fatal("timed out waiting for the daemon to shut down")
	}
}

// TestCheckMembershipConsistencyHealsOrphanedDqliteMember constructs the
// orphan of a half-removal, a dqlite member listed in neither
// core_cluster_members nor the truststore, the same way the k8sd reproducer
// does. The consistency check must repair it instead of wedging the cluster.
func TestCheckMembershipConsistencyHealsOrphanedDqliteMember(t *testing.T) {
	withBootstrappedCluster(t, func(ctx context.Context, s types.State, selfAddress string) {
		leader, err := s.Database().Leader(ctx)
		require.NoError(t, err)

		defer leader.Close()

		// The spare never runs, so nothing ever contacts or catches it up.
		err = leader.Add(ctx, dqliteclient.NodeInfo{ID: 42, Address: "127.0.0.1:1", Role: dqliteclient.Spare})
		require.NoError(t, err)

		nodes, err := s.Database().Cluster(ctx, leader)
		require.NoError(t, err)
		require.Len(t, nodes, 2, "expected the orphaned member to show up in dqlite")

		intState, err := internalState.ToInternal(s)
		require.NoError(t, err)

		// This is the call every join-token request and every non-forced
		// removal makes; it used to fail for good with the orphan present.
		err = intState.CheckMembershipConsistency(ctx)
		require.NoError(t, err)

		// The orphan got evicted, the real member is untouched.
		nodes, err = s.Database().Cluster(ctx, leader)
		require.NoError(t, err)

		addresses := []string{}
		for _, node := range nodes {
			addresses = append(addresses, node.Address)
		}

		require.Equal(t, []string{selfAddress}, addresses)
	})
}
