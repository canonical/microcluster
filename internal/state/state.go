package state

import (
	"context"
	"crypto/x509"
	"database/sql"
	"fmt"
	"log/slog"
	"math/rand"
	"net/url"
	"slices"
	"sort"
	"time"

	dqliteClient "github.com/canonical/go-dqlite/v3/client"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"

	"github.com/canonical/microcluster/v4/internal/cluster"
	internalConfig "github.com/canonical/microcluster/v4/internal/config"
	"github.com/canonical/microcluster/v4/internal/db"
	"github.com/canonical/microcluster/v4/internal/endpoints"
	"github.com/canonical/microcluster/v4/internal/log"
	internalClient "github.com/canonical/microcluster/v4/internal/rest/client"
	"github.com/canonical/microcluster/v4/internal/trust"
	"github.com/canonical/microcluster/v4/microcluster/types"
)

// InternalState is a gateway to the stateful components of the microcluster daemon.
type InternalState struct {
	// Context.
	Context context.Context

	// Ready channel.
	ReadyCh chan struct{}

	// ShutdownDoneCh receives the result of the d.Stop() function and tells the daemon to end.
	ShutdownDoneCh chan error

	// Endpoints manages the network and unix socket listeners.
	Endpoints *endpoints.Endpoints

	// Local daemon's config.
	LocalConfig func() *internalConfig.DaemonConfig

	// SetConfig Applies and commits to memory the supplied daemon configuration.
	SetConfig func(types.Location) error

	// Initialize APIs and bootstrap/join database.
	StartAPI func(ctx context.Context, bootstrap bool, initConfig map[string]string, joinAddresses ...string) error

	// Update the additional listeners.
	UpdateServers func() error

	// ReloadCert reloads the given keypair from the state directory.
	ReloadCert func(name types.CertificateName) error

	// StopListeners stops the network listeners and servers, and the fsnotify listener.
	StopListeners func() error

	// Stop fully stops the daemon, its database, all listeners, and all servers.
	Stop func() (exit func(), stopErr error)

	// RestartDB closes and restarts the dqlite database, applying any pending configuration
	// changes such as an updated failure-domain without a full daemon restart.
	RestartDB func() error

	// Runtime extensions.
	Extensions types.Extensions

	// Hooks contain external implementations that are triggered by specific cluster actions.
	Hooks *types.Hooks

	InternalFileSystem       func() types.OS
	InternalAddress          func() *url.URL
	InternalName             func() string
	InternalVersion          func() string
	InternalServerCert       func() *shared.CertInfo
	InternalClusterCert      func() *shared.CertInfo
	InternalDatabase         *db.DqliteDB
	InternalRemotes          func() *trust.Remotes
	InternalExtensionServers func() []string
}

// FileSystem can be used to inspect the microcluster filesystem.
func (s *InternalState) FileSystem() types.OS {
	return s.InternalFileSystem()
}

// Address returns the core microcluster listen address.
func (s *InternalState) Address() *url.URL {
	return s.InternalAddress()
}

// Name returns the cluster name for the local system.
func (s *InternalState) Name() string {
	return s.InternalName()
}

// Version is provided by the MicroCluster consumer. The daemon includes it in
// its /cluster/1.0 response.
func (s *InternalState) Version() string {
	return s.InternalVersion()
}

// ServerCert returns the keypair identifying the local system.
func (s *InternalState) ServerCert() *shared.CertInfo {
	return s.InternalServerCert()
}

// ClusterCert returns the keypair identifying the cluster.
func (s *InternalState) ClusterCert() *shared.CertInfo {
	return s.InternalClusterCert()
}

// Database allows access to the dqlite database.
func (s *InternalState) Database() types.DB {
	return s.InternalDatabase
}

// Truststore returns the local record of cluster members in the truststore.
func (s *InternalState) Truststore() types.Store {
	return s.InternalRemotes()
}

// ExtensionServers returns an immutable list of the daemon's additional listeners.
func (s *InternalState) ExtensionServers() []string {
	return s.InternalExtensionServers()
}

// HasExtension returns whether the given API extension is supported.
func (s *InternalState) HasExtension(ext string) bool {
	return s.Extensions.HasExtension(ext)
}

func (s *InternalState) Connect() types.Connector {
	return s
}

// Cluster returns a client for every member of a cluster, except
// this one.
// All requests made by the client will have the UserAgentNotifier header set
// if isNotification is true.
// Uses the trust store instead of database for better fault tolerance -
// trust store is updated on heartbeats and shouldn't contain crashed nodes.
func (s *InternalState) Cluster(isNotification bool) (types.Clients, error) {
	publicKey, err := s.ClusterCert().PublicKeyX509()
	if err != nil {
		return nil, err
	}

	// Use trust store instead of database - it's updated on heartbeats
	// and is more likely to reflect current reachable cluster state
	remotes := s.Truststore()
	allClients, err := remotes.RemoteClients(isNotification, s.ServerCert(), publicKey)
	if err != nil {
		return nil, err
	}

	// Filter out ourselves from the client list
	clients := make(types.Clients, 0, len(allClients)-1)
	for _, client := range allClients {
		if s.Address().Host != client.URL().Host {
			clients = append(clients, client)
		}
	}

	return clients, nil
}

// Leader returns a client connected to the dqlite leader.
func (s *InternalState) Leader(isNotification bool) (types.Client, error) {
	ctx, cancel := context.WithTimeout(s.Context, time.Second*30)
	defer cancel()

	leaderClient, err := s.Database().Leader(ctx)
	if err != nil {
		return nil, err
	}

	leaderInfo, err := leaderClient.Leader(ctx)
	if err != nil {
		return nil, err
	}

	publicKey, err := s.ClusterCert().PublicKeyX509()
	if err != nil {
		return nil, err
	}

	url := &api.NewURL().Scheme("https").Host(leaderInfo.Address).URL
	c, err := internalClient.New(url, s.ServerCert(), publicKey, isNotification)
	if err != nil {
		return nil, err
	}

	return c, nil
}

// Member returns a client to a specific cluster member based on the given url.
// An additional certificate can be provided to verify the remote endpoint.
func (s *InternalState) Member(url *url.URL, isNotification bool, cert *x509.Certificate) (types.Client, error) {
	// If no certificate was provided fallback to the cluster cert.
	if cert == nil {
		var err error

		cert, err = s.ClusterCert().PublicKeyX509()
		if err != nil {
			return nil, err
		}
	}

	c, err := internalClient.New(url, s.ServerCert(), cert, isNotification)
	if err != nil {
		return nil, err
	}

	return c, nil
}

// RandomMember returns a client for a random cluster member.
func (s *InternalState) RandomMember(isNotification bool) (types.Client, error) {
	clusterClients, err := s.Cluster(isNotification)
	if err != nil {
		return nil, err
	}

	clusterClientNum := len(clusterClients)

	switch clusterClientNum {
	case 0:
		// Returns an error if the cluster is uninitialized (not bootstrapped, not joined).
		return nil, fmt.Errorf("Cluster is uninitialized or has no other members")
	case 1:
		// Returns the only available client if cluster size is 1.
		return clusterClients[0], nil
	default:
		// Returns a randomly selected client for clusters with multiple members.
		return clusterClients[rand.Intn(clusterClientNum)], nil
	}
}

// ToInternal returns the underlying InternalState from the exposed State interface.
func ToInternal(s types.State) (*InternalState, error) {
	internal, ok := s.(*InternalState)
	if ok {
		return internal, nil
	}

	return nil, fmt.Errorf("Underlying State is not an InternalState")
}

// CheckMembershipConsistency verifies that core_cluster_members, truststore, and dqlite
// all have consistent membership information. This should be called before any member
// add/remove operations or join token generation to ensure the cluster is in a healthy state.
func (s *InternalState) CheckMembershipConsistency(ctx context.Context) error {
	// Assign a context timeout if we don't already have one.
	_, ok := ctx.Deadline()
	if !ok {
		timeoutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ctx = timeoutCtx
		defer cancel()
	}

	for {
		coreClusterMembers, truststoreRemotes, dqliteNodes, err := s.getMembershipData(ctx)
		if err != nil {
			return fmt.Errorf("Failed to gather membership data for consistency check: %w", err)
		}

		err = s.checkMembershipConsistency(coreClusterMembers, truststoreRemotes, dqliteNodes)
		if err != nil {
			// Repair before failing: a dqlite member with no database row is an orphan
			// of a failed removal, never a member on its way in, so evict it and re-check.
			healErr := s.healDqliteMembership(ctx, coreClusterMembers, dqliteNodes)
			if healErr != nil {
				logger, loggerErr := log.LoggerFromContext(ctx)

				if loggerErr == nil {
					logger.Warn("Failed to repair dqlite membership", slog.String("error", healErr.Error()))
				}
			}

			select {
			case <-ctx.Done():
				if healErr != nil {
					return fmt.Errorf("Membership consistency check failed (%v) and repair failed: %w", err, healErr)
				}

				return fmt.Errorf("Membership consistency check failed: %w", err)
			case <-time.After(200 * time.Millisecond):
				continue
			}
		}

		return nil
	}
}

// healDqliteMembership evicts dqlite members whose address has no core_cluster_members row;
// joins write that row before entering dqlite, so a missing row is a failed removal's orphan.
func (s *InternalState) healDqliteMembership(ctx context.Context, coreClusterMembers []cluster.CoreClusterMember, dqliteNodes []dqliteClient.NodeInfo) error {
	if len(dqliteNodes) == 0 {
		return nil
	}

	dbAddresses := make(map[string]struct{}, len(coreClusterMembers))
	for _, member := range coreClusterMembers {
		dbAddresses[member.Address] = struct{}{}
	}

	var orphaned []dqliteClient.NodeInfo
	for _, node := range dqliteNodes {
		_, ok := dbAddresses[node.Address]

		if !ok {
			orphaned = append(orphaned, node)
		}
	}

	if len(orphaned) == 0 {
		return nil
	}

	leader, err := s.InternalDatabase.Leader(ctx)
	if err != nil {
		return fmt.Errorf("Failed to connect to the dqlite leader: %w", err)
	}

	defer leader.Close()

	leaderInfo, err := leader.Leader(ctx)
	if err != nil {
		return fmt.Errorf("Failed to determine the dqlite leader: %w", err)
	}

	logger, loggerErr := log.LoggerFromContext(ctx)

	for _, node := range orphaned {
		// Evicting the leader would transfer leadership mid-check; that needs manual recovery.
		if node.Address == leaderInfo.Address {
			return fmt.Errorf("Refusing to evict dqlite leader %q (%d), manual recovery is required", node.Address, node.ID)
		}

		err = db.RemoveDqliteMember(ctx, s.InternalDatabase.Leader, node.ID)
		if err != nil {
			return fmt.Errorf("Failed to evict dqlite member %q (%d): %w", node.Address, node.ID, err)
		}

		if loggerErr == nil {
			logger.Warn("Evicted orphaned dqlite member", slog.String("address", node.Address), slog.Uint64("id", node.ID))
		}
	}

	return nil
}

// getMembershipData retrieves membership information from all sources.
func (s *InternalState) getMembershipData(ctx context.Context) ([]cluster.CoreClusterMember, map[string]types.Remote, []dqliteClient.NodeInfo, error) {
	// Get database core cluster members
	var coreClusterMembers []cluster.CoreClusterMember
	err := s.Database().Transaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		coreClusterMembers, err = cluster.GetCoreClusterMembers(ctx, tx)
		return err
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("Failed to get core cluster members from database: %w", err)
	}

	// Get truststore remotes
	truststoreRemotes := s.Truststore().RemotesByName()

	// Get dqlite cluster info
	leaderClient, err := s.Database().Leader(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("Failed to get dqlite leader: %w", err)
	}

	// Get dqlite cluster members
	dqliteNodes, err := s.Database().Cluster(ctx, leaderClient)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("Failed to get dqlite cluster info: %w", err)
	}

	return coreClusterMembers, truststoreRemotes, dqliteNodes, nil
}

// checkMembershipConsistency checks consistency across all three membership sources using addresses.
func (s *InternalState) checkMembershipConsistency(coreClusterMembers []cluster.CoreClusterMember, truststoreRemotes map[string]types.Remote, dqliteNodes []dqliteClient.NodeInfo) error {
	// Collect addresses from each source into sorted slices
	var coreClusterAddresses []string
	for _, member := range coreClusterMembers {
		coreClusterAddresses = append(coreClusterAddresses, member.Address)
	}

	sort.Strings(coreClusterAddresses)

	var trustAddresses []string
	for _, remote := range truststoreRemotes {
		trustAddresses = append(trustAddresses, remote.Address.String())
	}

	sort.Strings(trustAddresses)

	var dqliteAddresses []string
	for _, node := range dqliteNodes {
		dqliteAddresses = append(dqliteAddresses, node.Address)
	}

	sort.Strings(dqliteAddresses)

	// Check if all three slices are equal
	if !slices.Equal(coreClusterAddresses, trustAddresses) || !slices.Equal(coreClusterAddresses, dqliteAddresses) {
		return fmt.Errorf("Microcluster node membership is inconsistent across core_cluster_members (%v), truststore (%v) and dqlite (%v)", coreClusterAddresses, trustAddresses, dqliteAddresses)
	}

	return nil
}
