package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"net/http/pprof"
	"runtime/debug"

	"github.com/Kodiqa-Solutions/VaultS3/internal/accesslog"
	"github.com/Kodiqa-Solutions/VaultS3/internal/api"
	"github.com/Kodiqa-Solutions/VaultS3/internal/backup"
	"github.com/Kodiqa-Solutions/VaultS3/internal/bucketcrypto"
	"github.com/Kodiqa-Solutions/VaultS3/internal/bucketkeys"
	"github.com/Kodiqa-Solutions/VaultS3/internal/cluster"
	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
	"github.com/Kodiqa-Solutions/VaultS3/internal/dashboard"
	"github.com/Kodiqa-Solutions/VaultS3/internal/durable"
	"github.com/Kodiqa-Solutions/VaultS3/internal/erasure"
	"github.com/Kodiqa-Solutions/VaultS3/internal/iam"
	"github.com/Kodiqa-Solutions/VaultS3/internal/lambda"
	"github.com/Kodiqa-Solutions/VaultS3/internal/lifecycle"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metrics"
	"github.com/Kodiqa-Solutions/VaultS3/internal/middleware"
	"github.com/Kodiqa-Solutions/VaultS3/internal/migrate"
	"github.com/Kodiqa-Solutions/VaultS3/internal/notify"
	"github.com/Kodiqa-Solutions/VaultS3/internal/ratelimit"
	"github.com/Kodiqa-Solutions/VaultS3/internal/replication"
	"github.com/Kodiqa-Solutions/VaultS3/internal/s3"
	"github.com/Kodiqa-Solutions/VaultS3/internal/scanner"
	"github.com/Kodiqa-Solutions/VaultS3/internal/search"
	"github.com/Kodiqa-Solutions/VaultS3/internal/selfupdate"
	"github.com/Kodiqa-Solutions/VaultS3/internal/snapshot"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
	"github.com/Kodiqa-Solutions/VaultS3/internal/tiering"
	"github.com/Kodiqa-Solutions/VaultS3/internal/vector"
)

// Version is the running build version, set by main from the -ldflags value.
var Version = "dev"

// LogBroadcaster, when set by main before New, receives a copy of every log
// line for the dashboard's live log view (/api/v1/logs). That view answered 503
// forever because nothing ever fed it.
var LogBroadcaster *api.LogBroadcaster

// reapClient issues the best-effort inter-node object-delete broadcasts (issue
// #34 layer 2), and replClient streams object data to replica-set peers (issue
// #37, replica_count > 1). Both share the pooled inter-node transport so they
// reuse connections instead of opening one per call: at cluster write rates that
// churn is what starves a node of ephemeral ports and makes connects to it fail
// intermittently (issue #42).
//
// replClient takes no overall timeout, because that would cap the whole request
// including the body and so break large objects; its setup is bounded by the
// shared transport's dial timeout.
var reapClient = cluster.InterNodeClient(10 * time.Second)

var replClient = cluster.InterNodeClient(0)

// replicaPatience is how long a node may take to accept more of a copy.
const replicaPatience = 2 * time.Minute

// clusterControllerAdapter adapts *cluster.Node to api.ClusterController so the
// admin API can drive membership without importing internal/cluster's raft types.
type clusterControllerAdapter struct {
	n  *cluster.Node
	rt *cluster.ShardRuntime
}

func (a clusterControllerAdapter) SelfID() string             { return a.n.NodeID() }
func (a clusterControllerAdapter) IsLeader() bool             { return a.n.IsLeader() }
func (a clusterControllerAdapter) LeaderID() string           { return a.n.LeaderID() }
func (a clusterControllerAdapter) Join(id, addr string) error { return a.n.Join(id, addr) }
func (a clusterControllerAdapter) Leave(id string) error      { return a.n.Leave(id) }

// ShardMap reports the committed metadata shard assignment. A read error is
// reported as "no map" after logging: this endpoint is informational, and an
// unreadable map is not an assignment the caller should act on.
func (a clusterControllerAdapter) ShardMap() *api.ShardAssignment {
	m, err := a.n.CommittedShardMap()
	if err != nil {
		slog.Warn("cluster: cannot read the committed shard map", "error", err)
		return nil
	}
	if m == nil {
		return nil
	}
	return &api.ShardAssignment{
		Version:  m.Version,
		Epoch:    m.Epoch,
		Shards:   m.Shards,
		Replicas: m.Replicas,
		Members:  m.Members,
		Founders: m.Founders,
	}
}

// LocalShards reports the metadata shard groups this node is running, which is
// how an operator watches reconciliation: a group whose Raft members differ from
// the committed assignment is one the reconciler is still working on.
func (a clusterControllerAdapter) LocalShards() []api.LocalShard {
	if a.rt == nil {
		return nil
	}
	shards := a.rt.Shards()
	sort.Ints(shards)
	out := make([]api.LocalShard, 0, len(shards))
	for _, shard := range shards {
		g, err := a.rt.Group(shard)
		if err != nil {
			continue
		}
		ls := api.LocalShard{Shard: shard, IsLeader: g.IsLeader(), LeaderID: g.LeaderID()}
		if servers, err := g.Members(); err == nil {
			for _, srv := range servers {
				ls.Members = append(ls.Members, string(srv.ID))
			}
		}
		out = append(out, ls)
	}
	return out
}

func (a clusterControllerAdapter) Members() []api.ClusterMember {
	leaderID := a.n.LeaderID()
	members := a.n.MembersInfo()
	out := make([]api.ClusterMember, 0, len(members))
	for _, m := range members {
		out = append(out, api.ClusterMember{
			NodeID:   m.ID,
			Address:  m.Address,
			Suffrage: m.Suffrage,
			Leader:   m.ID == leaderID,
		})
	}
	return out
}

type Server struct {
	cfg                  *config.Config
	store                *metadata.Store
	copies               *metadata.CopyIndex // cluster only: which object each local data file holds
	space                *storage.SpaceGuard // free disk space reserve (storage.min_free_mb)
	metaStore            metadata.StoreAPI
	engine               storage.Engine
	keyMgr               *bucketcrypto.Manager
	s3h                  *s3.Handler
	metrics              *metrics.Collector
	activity             *api.ActivityLog
	accessLog            *accesslog.AccessLogger
	notifyDisp           *notify.Dispatcher
	replWorker           *replication.Worker
	biDirWorker          *replication.BiDirectionalWorker
	replicationFunc      func(eventType, bucket, key string, size int64, etag, versionID string)
	notifyFunc           func(eventType, bucket, key string, size int64, etag, versionID string) // S3 and dashboard writes
	lambdaFunc           func(eventType, bucket, key string, size int64, etag, versionID string) // nil without lambda
	deleteClocks         *replication.DeleteClocks                                               // active-active only
	searchIndex          *search.Index
	eventBus             *api.EventBus
	traceBus             *api.TraceBroadcaster
	vectorMgr            *vector.Manager
	scanWorker           *scanner.Scanner
	tieringMgr           *tiering.Manager
	backupSched          *backup.Scheduler
	rateLimiter          *ratelimit.Limiter
	lambdaMgr            *lambda.TriggerManager
	accessUpdater        *metadata.AccessUpdater
	clusterNode          *cluster.Node
	clusterProxy         *cluster.Proxy
	generatedAdminSecret string
	shardService         *cluster.ShardService
	shardRuntime         *cluster.ShardRuntime
	shardRouter          *cluster.ShardRouter
	failoverProxy        *cluster.FailoverProxy
	failureDetector      *cluster.FailureDetector
	rebalancer           *cluster.Rebalancer
	replicaRepairer      *cluster.ReplicaRepairer
	ecHealer             *erasure.Healer
	s3Auth               *s3.Authenticator
	writable             *atomic.Bool // node-local write gate shared by the S3 + admin handlers (drain)
	// reapElsewhere drops an object's data on the OTHER nodes; nil single-node.
	// Held here so background sweeps (lifecycle expiry) reclaim cluster-wide too,
	// not just the request-path deletes (issue #47).
	reapElsewhere      func(bucket, key, versionID string)
	migrationPlacement storage.Placement
}

func New(cfg *config.Config) (*Server, error) {
	// Set before any store opens: a cluster node re-applies its Raft log as
	// soon as it starts, and must apply it under the rule every node uses.
	metadata.SetVersionOrdering(versionOrderingFor(cfg))

	// Initialize storage engine
	fs, err := storage.NewFileSystem(cfg.Storage.DataDir)
	if err != nil {
		return nil, fmt.Errorf("init storage: %w", err)
	}
	// Keys are file names, so a volume that ignores case or Unicode
	// normalization gives two keys one file. Said once at startup; running on
	// such a volume stays allowed, as it was.
	storage.WarnIfKeysFold("data_dir", cfg.Storage.DataDir)
	setIdleTimeout(cfg.Server)
	setSendTimeout(cfg.Server)
	// Archives staged by a run that was stopped mid-upload are never used.
	if err := s3.ClearSnowballStaging(cfg.Storage.DataDir); err != nil {
		slog.Warn("could not clear staged Snowball archives", "error", err)
	}

	var engine storage.Engine = fs
	var perBucketEngine *storage.PerBucketEngine

	// The cold tier goes directly under the hot filesystem, below every other
	// layer, because the tiering manager moves an object's file as it is on
	// disk (encrypted, compressed). Reads that find no hot file read the cold
	// one, so a moved object stays readable through the same stack.
	var coldFS *storage.FileSystem
	if cfg.Tiering.Enabled && cfg.Tiering.ColdDataDir != "" {
		if err := checkColdDirSeparate(cfg.Storage.DataDir, cfg.Tiering.ColdDataDir); err != nil {
			return nil, err
		}
		coldFS, err = storage.NewFileSystem(cfg.Tiering.ColdDataDir)
		if err != nil {
			return nil, fmt.Errorf("init cold storage: %w", err)
		}
		storage.WarnIfKeysFold("tiering.cold_data_dir", cfg.Tiering.ColdDataDir)
		engine = storage.NewColdTier(fs, coldFS)
	}

	// Wrap with encryption if enabled (SSE-S3 or SSE-KMS)
	if cfg.Encryption.Enabled {
		if cfg.Encryption.PerBucket {
			// Per-bucket encryption: the configured key is the master KEK; objects are
			// encrypted with a per-bucket data key (provisioned on opt-in). The manager
			// is wired after the metadata store is ready.
			if _, err := cfg.Encryption.KeyBytes(); err != nil {
				return nil, fmt.Errorf("per-bucket encryption needs a valid master key: %w", err)
			}
			legacy, err := cfg.Encryption.LegacyKeyBytes()
			if err != nil {
				return nil, fmt.Errorf("encryption config: %w", err)
			}
			pe, err := storage.NewPerBucketEngine(engine, legacy)
			if err != nil {
				return nil, fmt.Errorf("init per-bucket encryption: %w", err)
			}
			engine = pe
			perBucketEngine = pe
			slog.Info("per-bucket encryption enabled (per-bucket keys, opt-in via PUT ?encryption)")
		} else if cfg.Encryption.KMS.Enabled {
			// SSE-KMS: use KMS for key management
			kms := storage.NewKMS(storage.KMSConfig{
				Provider:   cfg.Encryption.KMS.Provider,
				VaultAddr:  cfg.Encryption.KMS.VaultAddr,
				VaultToken: cfg.Encryption.KMS.VaultToken,
				KeyName:    cfg.Encryption.KMS.KeyName,
				LocalKey:   cfg.Encryption.KMS.LocalKey,
			})
			keyName := cfg.Encryption.KMS.KeyName
			if keyName == "" {
				keyName = "vaults3-default"
			}
			enc, err := storage.NewKMSEncryptedEngine(engine, kms, keyName)
			if err != nil {
				return nil, fmt.Errorf("init KMS encryption: %w", err)
			}
			engine = enc
			slog.Info("SSE-KMS encryption enabled", "provider", cfg.Encryption.KMS.Provider, "key", keyName)
		} else {
			// SSE-S3: static key
			keyBytes, err := cfg.Encryption.KeyBytes()
			if err != nil {
				return nil, fmt.Errorf("encryption config: %w", err)
			}
			enc, err := storage.NewEncryptedEngine(engine, keyBytes)
			if err != nil {
				return nil, fmt.Errorf("init encryption: %w", err)
			}
			engine = enc
			slog.Info("SSE-S3 encryption enabled", "algorithm", "AES-256-GCM")
		}
	}

	// Compression is wrapped LAST, which makes it the OUTER engine: a write is
	// compressed and only then encrypted, so the compressor sees plaintext.
	//
	// It used to be wrapped first, which put encryption on the outside and handed
	// the compressor ciphertext. Ciphertext does not compress (measured 1.00x on a
	// highly repetitive payload), so with encryption on, compression did nothing
	// at all while still costing the CPU to attempt it.
	//
	// Objects written under the old layering are compress(encrypt(plaintext)) and
	// still read: openSealed in the storage package unwraps an outer compression
	// before the blob reaches the decryptor. Nothing has to be rewritten, and both
	// layouts can coexist in one bucket forever.
	var compressor *storage.CompressedEngine
	if cfg.Compression.Enabled {
		compressor = storage.NewCompressedEngine(engine)
		engine = compressor
		// Writes are zstd; gzip is still decoded on read for objects written by
		// older versions. The log said "gzip" long after that stopped being true.
		slog.Info("compression enabled", "algorithm", "zstd", "reads", "zstd+gzip",
			"compresses", "plaintext, before encryption")
	}

	// Wrap with erasure coding if enabled
	var ecEngine *erasure.Engine
	var ecHealer *erasure.Healer
	if cfg.Erasure.Enabled {
		ec, err := erasure.NewEngine(engine, cfg.Erasure)
		if err != nil {
			return nil, fmt.Errorf("init erasure coding: %w", err)
		}
		ecEngine = ec
		engine = ec
		for _, dir := range cfg.Erasure.DataDirs {
			storage.WarnIfKeysFold("erasure.data_dirs", dir)
		}
		slog.Info("erasure coding enabled",
			"data_shards", cfg.Erasure.DataShards,
			"parity_shards", cfg.Erasure.ParityShards,
			"block_size", cfg.Erasure.BlockSize,
			"extra_dirs", len(cfg.Erasure.DataDirs),
		)
	}

	// Wrap with small-file packing if enabled (experimental). Small objects are
	// packed as zstd frames into large volume files; large objects fall through to
	// the layers below. Packed frames bypass the encryption/erasure layers, so for
	// now packing is mutually exclusive with them.
	if cfg.Packing.Enabled {
		if cfg.Encryption.Enabled || cfg.Erasure.Enabled {
			slog.Warn("small-file packing disabled: it does not yet compose with encryption or erasure coding")
		} else {
			pe, err := storage.NewPackedEngine(engine, cfg.Packing.MaxObjectSize, cfg.Packing.VolumeMaxSize)
			if err != nil {
				return nil, fmt.Errorf("init packing: %w", err)
			}
			engine = pe
			slog.Info("small-file packing enabled",
				"max_object_size", cfg.Packing.MaxObjectSize,
				"volume_max_size", cfg.Packing.VolumeMaxSize,
			)
			if cfg.Packing.CompactIntervalHours > 0 {
				ratio := cfg.Packing.CompactMinDeadRatio
				if ratio <= 0 {
					ratio = 0.5
				}
				interval := time.Duration(cfg.Packing.CompactIntervalHours) * time.Hour
				go func() {
					t := time.NewTicker(interval)
					defer t.Stop()
					for range t.C {
						if n, err := pe.Compact(ratio); err != nil {
							slog.Error("pack compaction failed", "error", err)
						} else if n > 0 {
							slog.Info("pack compaction reclaimed space", "bytes", n)
						}
					}
				}()
			}
		}
	}

	// Initialize metadata store
	metaDir := cfg.Storage.MetadataDir
	if err := durable.MkdirAll(metaDir, 0755); err != nil {
		return nil, fmt.Errorf("create metadata dir: %w", err)
	}
	store, err := metadata.NewStore(filepath.Join(metaDir, "vaults3.db"))
	if err != nil {
		return nil, fmt.Errorf("init metadata: %w", err)
	}
	// The free disk space reserve (storage.min_free_mb), over every folder the
	// server writes, and enforced on every write of object data.
	spaceDirs := []string{cfg.Storage.DataDir, cfg.Storage.MetadataDir}
	if cfg.Cluster.Enabled && cfg.Cluster.DataDir != "" {
		spaceDirs = append(spaceDirs, cfg.Cluster.DataDir)
	}
	if cfg.Tiering.Enabled {
		spaceDirs = append(spaceDirs, cfg.Tiering.ColdDataDir)
	}
	if cfg.Erasure.Enabled {
		spaceDirs = append(spaceDirs, cfg.Erasure.DataDirs...)
	}
	space := storage.NewSpaceGuard(uint64(cfg.Storage.MinFreeMB)<<20, spaceDirs...)

	// On a cluster each node records which object each of its local data
	// files holds, to recognise a copy left behind by an overwrite it missed.
	var copyIndex *metadata.CopyIndex
	if cfg.Cluster.Enabled {
		if copyIndex, err = metadata.OpenCopyIndex(filepath.Join(metaDir, "local-copies.db")); err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("open the local copy index: %w", err)
		}
		engine = storage.NewForgetOnWrite(engine, copyIndex)
		// Copies staged by a previous run cannot be read (their keys were in
		// that process's memory).
		storage.ClearStaging(engine.DataDir())
	}
	// Outermost, so a refused write changes nothing below it (not even a
	// copy record).
	engine = storage.NewGuardedEngine(engine, space)

	// Initialize cluster if enabled
	var clusterNode *cluster.Node
	var clusterProxy *cluster.Proxy
	var shardService *cluster.ShardService
	var shardRuntime *cluster.ShardRuntime
	var shardRouter *cluster.ShardRouter
	if cfg.Cluster.Enabled {
		// Normalise here rather than letting each component default its own copy,
		// so the shard service and the Raft node agree on the replica count.
		cluster.ApplyDefaults(&cfg.Cluster)
		// Node-to-node calls follow the server's own TLS setting. Control-plane
		// calls always used http://, so the cluster secret crossed the wire in
		// cleartext even with TLS on.
		if cfg.Server.TLS.Enabled {
			cluster.SetInterNodeScheme("https")
		}
		// A cluster with no shared secret cannot authenticate its own inter-node
		// traffic, and those endpoints are registered on the public S3 port. They
		// now fail closed, so an unset secret would mean a cluster that cannot
		// talk to itself: better to say so at startup than to fail on the first
		// replication call. It also closes the hole where an unset secret left
		// object deletion, reclaim and Raft membership open to anyone who could
		// reach the port (security assessment finding 7).
		if cfg.Cluster.Secret == "" {
			store.Close()
			return nil, fmt.Errorf("cluster.enabled is true but cluster.secret is empty: " +
				"inter-node endpoints are served on the API port and are authenticated with this secret, " +
				"so set cluster.secret (or VAULTS3_CLUSTER_SECRET) to a value shared by every node")
		}
		if cfg.Cluster.Secret == cfg.Auth.AdminSecretKey {
			slog.Warn("cluster.secret is the admin secret key: whoever knows it controls the nodes, also after the admin password is changed. Give the cluster a secret of its own")
		}
		// Sharding splits object metadata across independent Raft groups, so the
		// shard count fixes which bucket lives in which group and cannot change
		// afterwards. A count larger than a node could run is refused rather than
		// clamped: a silent adjustment would leave an operator believing their
		// metadata is spread differently than it is (issue #50).
		if cfg.Cluster.MetadataShards > cluster.MaxMetadataShards {
			store.Close()
			return nil, fmt.Errorf("cluster.metadata_shards is %d, which is more than the %d this build supports",
				cfg.Cluster.MetadataShards, cluster.MaxMetadataShards)
		}
		// Turning sharding on for a cluster that already holds object metadata
		// would leave every existing record in the control group, which nothing
		// reads once objects are routed to shards: the data would still be on
		// disk and every object would 404. There is no in-place migration, so
		// this is refused rather than attempted.
		if cfg.Cluster.MetadataShards > 1 {
			hasObjects, err := store.HasObjectMetadata()
			if err != nil {
				store.Close()
				return nil, fmt.Errorf("check existing object metadata: %w", err)
			}
			if hasObjects {
				store.Close()
				return nil, fmt.Errorf("cluster.metadata_shards is %d, but this node's metadata store already holds object metadata "+
					"that was written unsharded; there is no in-place migration, so either set metadata_shards back to 1 "+
					"or start a new sharded cluster and copy the objects across (see docs/design/sharded-metadata.md)",
					cfg.Cluster.MetadataShards)
			}
		}
		node, err := cluster.NewNode(cfg.Cluster, store)
		if err != nil {
			store.Close()
			return nil, fmt.Errorf("init cluster: %w", err)
		}
		clusterNode = node

		// Build hash ring from configured peers + self
		vnodes := cfg.Cluster.Placement.VirtualNodes
		if vnodes <= 0 {
			vnodes = 128
		}
		ring := cluster.NewHashRing(vnodes)
		ring.AddNode(cfg.Cluster.NodeID)

		// Build peer API address map
		nodeAddrs := make(map[string]string)
		apiPort := cfg.Cluster.APIPort
		if apiPort == 0 {
			apiPort = cfg.Server.Port
		}
		nodeAddrs[cfg.Cluster.NodeID] = fmt.Sprintf("%s:%d", cfg.Cluster.BindAddr, apiPort)

		// Add peers to ring and address map
		for _, peer := range cfg.Cluster.Peers {
			nodeID, _, ok := cluster.ParsePeer(peer)
			if !ok {
				continue
			}
			ring.AddNode(nodeID)
		}
		// Explicit peer API addresses override auto-derived ones
		for nodeID, addr := range cfg.Cluster.PeerAPIs {
			nodeAddrs[nodeID] = addr
			if !ring.HasNode(nodeID) {
				ring.AddNode(nodeID)
			}
		}

		clusterProxy = cluster.NewProxy(ring, node, cfg.Cluster.Placement, nodeAddrs)
		// Metadata sharding (issue #50). The shard groups share the control
		// group's Raft port through the transport mux, resolve peer addresses
		// through the control group's live membership, and are supervised by one
		// loop that creates the assignment, keeps this node's groups in step with
		// it, and reconciles each shard's own Raft configuration.
		if cfg.Cluster.MetadataShards > 1 {
			mux := node.TransportMux()
			if mux == nil {
				node.Shutdown()
				store.Close()
				return nil, fmt.Errorf("cluster: metadata sharding needs the shared Raft transport, which this node did not start")
			}
			shardRuntime = cluster.NewShardRuntime(cfg.Cluster.NodeID, cfg.Cluster.DataDir, mux, node.ShardAddressProvider())
			proxy := clusterProxy
			shardRouter = cluster.NewShardRouter(cfg.Cluster.NodeID, shardRuntime, func(nodeID string) (string, bool) {
				addr, ok := proxy.NodeAddrs()[nodeID]
				return addr, ok && addr != ""
			}, cfg.Cluster.Secret)
			shardService = cluster.NewShardService(cfg.Cluster.NodeID, node, node.CommittedShardMap,
				ring, shardRuntime, shardRouter, node.ShardAddressProvider(),
				cfg.Cluster.MetadataShards, cfg.Cluster.MetadataReplicas)
			slog.Info("cluster: metadata sharding enabled",
				"shards", cfg.Cluster.MetadataShards, "replicas", cfg.Cluster.MetadataReplicas)
		}
		// Pin peers to their configured API addresses so the Raft-derived ones,
		// which assume every node shares this node's API port, cannot replace them.
		clusterProxy.SetPeerAPIs(cfg.Cluster.PeerAPIs)
		slog.Info("cluster mode enabled",
			"node_id", cfg.Cluster.NodeID,
			"ring_nodes", ring.NodeCount(),
			"replica_count", cfg.Cluster.Placement.ReplicaCount,
		)
	}

	// When clustered, route metadata WRITES through Raft consensus so every node
	// converges; reads stay local. Single-node uses the store directly. Handlers
	// depend on the metadata.StoreAPI interface, which both satisfy.
	var metaStore metadata.StoreAPI = store
	if clusterNode != nil {
		distributed := metadata.NewDistributedStore(store, clusterNode)
		metaStore = distributed
		slog.Info("cluster: metadata writes routed through Raft consensus")
		if shardRouter != nil {
			// Object metadata now lives in the shard that owns its bucket, and is
			// reached with one store-level hop when this node holds no copy of
			// that shard. Everything else stays in the control group (issue #50).
			metaStore = metadata.NewShardedStore(distributed, shardRouter)
		}
	}

	// The compressor asks an object's record only for a blob in one of the two
	// layouts it no longer writes, to tell its own old output from a user's
	// gzip or zstd file stored as it came while compression was off.
	if compressor != nil {
		compressor.RecordSize = func(bucket, key, versionID string) (int64, bool) {
			var m *metadata.ObjectMeta
			if versionID == "" {
				m, _ = metaStore.GetObjectMeta(bucket, key)
			} else {
				m, _ = metaStore.GetObjectVersion(bucket, key, versionID)
			}
			if m == nil || m.DeleteMarker {
				return 0, false
			}
			return m.Size, true
		}
	}

	// Initialize erasure healer if EC is enabled
	if ecEngine != nil {
		healInterval := cfg.Erasure.HealInterval
		if healInterval <= 0 {
			healInterval = 3600
		}
		ecHealer = erasure.NewHealer(metaStore, ecEngine, healInterval)

		// Let a bucket opt out of erasure coding, so data that is cheap to
		// recreate can be stored once instead of carrying parity (issue #39).
		// The global setting remains the default for buckets that say nothing.
		ecEngine.SetBucketPolicy(func(bucket string) bool {
			return metaStore.BucketDurability(bucket, true, 0).ErasureEnabled
		})
	}

	// Initialize failure detector and failover proxy if cluster is enabled
	var failureDetector *cluster.FailureDetector
	var failoverProxy *cluster.FailoverProxy
	// Resolved lazily: the replication closures below are built before the key
	// manager exists, but only ever run after it does.
	var bucketIsEncrypted func(bucket string) bool
	encryptedNow := func(bucket string) bool {
		return bucketIsEncrypted != nil && bucketIsEncrypted(bucket)
	}
	var rebalancer *cluster.Rebalancer
	var replicaRepairer *cluster.ReplicaRepairer
	if clusterNode != nil && clusterProxy != nil {
		// Failure detector
		failureDetector = cluster.NewFailureDetector(cfg.Cluster.NodeID, cfg.Cluster.Detector)
		for nodeID, addr := range clusterProxy.NodeAddrs() {
			failureDetector.AddNode(nodeID, addr)
		}

		// Failover proxy wraps the basic proxy with failure awareness
		failoverProxy = cluster.NewFailoverProxy(clusterProxy, failureDetector)

		// Wire callbacks: node down/recover → failover + rebalance
		rebalancer = cluster.NewRebalancer(metaStore, engine, clusterProxy.Ring(), clusterProxy, cfg.Cluster.NodeID, cfg.Cluster.Rebalance)

		// Restores a bucket's replica count after a node is lost. Rebalance only
		// moves objects whose owner changed, so without this an object that
		// simply lost a copy stayed short of its replica count forever.
		repairScheme := "http"
		if cfg.Server.TLS.Enabled {
			repairScheme = "https"
		}
		replicaRepairer = cluster.NewReplicaRepairer(
			metaStore, engine, clusterProxy.Ring(), clusterProxy,
			cfg.Cluster.NodeID, cfg.Cluster.Secret, repairScheme, cfg.Cluster.Repair,
		)
		replicaRepairer.SetBucketEncrypted(encryptedNow)
		replicaRepairer.SetCopyIndex(copyIndex)
		replicaRepairer.SetShardedMetadata(cfg.Cluster.MetadataShards > 1)

		failureDetector.SetCallbacks(
			// Rebalance no longer moves data (see internal/cluster/rebalance.go):
			// replica repair restores placement, so a membership change only
			// needs repair.
			func(nodeID string) {
				failoverProxy.OnNodeDown(nodeID)
			},
			func(nodeID string) {
				failoverProxy.OnNodeRecover(nodeID)
				// A node that just came back is the likeliest place for a copy
				// to be missing, so top up rather than wait for the next tick.
				replicaRepairer.Trigger()
			},
		)
	}

	// Initialize S3 authenticator
	auth := s3.NewAuthenticator(cfg.Auth.AdminAccessKey, cfg.Auth.AdminSecretKey, store,
		cfg.Security.IPAllowlist, cfg.Security.IPBlocklist)
	// Behind a reverse-proxy subpath, the client signs the URI with the prefix that
	// the proxy strips before we see it, so SigV4 verification must add it back to
	// match (issue #36). Reuses server.base_path.
	auth.SetBasePath(cfg.Server.BasePath, cfg.Server.TrustForwardedPrefix)

	// External authorization webhook (issue #52). Off unless configured. A bad
	// URL stops startup rather than failing every request once traffic arrives.
	if cfg.ExternalAuth.Enabled {
		ext, err := iam.NewExternalAuth(iam.ExternalAuthConfig{
			Enabled:       true,
			URL:           cfg.ExternalAuth.URL,
			Timeout:       time.Duration(cfg.ExternalAuth.TimeoutMs) * time.Millisecond,
			CacheTTL:      time.Duration(cfg.ExternalAuth.CacheTTLSecs) * time.Second,
			FailOpen:      cfg.ExternalAuth.FailOpen,
			Authoritative: cfg.ExternalAuth.Authoritative,
			Token:         cfg.ExternalAuth.Token,
		})
		if err != nil {
			store.Close()
			return nil, err
		}
		auth.SetExternalAuth(ext)
		slog.Info("external authorization enabled",
			"url", cfg.ExternalAuth.URL,
			"authoritative", cfg.ExternalAuth.Authoritative,
			"fail_open", cfg.ExternalAuth.FailOpen,
			"cache_ttl_secs", cfg.ExternalAuth.CacheTTLSecs,
			"evaluates", "non-admin identities only")
		if cfg.ExternalAuth.FailOpen {
			slog.Warn("external authorization is fail-open: a webhook that cannot be reached will ALLOW the request")
		}
		if cfg.ExternalAuth.Authoritative {
			slog.Warn("external authorization is authoritative: the webhook can grant access no IAM policy allows (an explicit Deny still wins)")
		}
		if cfg.ExternalAuth.CacheTTLSecs <= 0 {
			slog.Warn("external authorization has no decision cache, so every authorized request makes an HTTP call and throughput becomes whatever the endpoint can serve (measured 9x slower than the default 10s cache)")
		}
	}

	// generatedAdminSecret is non-empty only on a first run, and is printed once
	// when the server starts serving.
	generatedAdminSecret := ""
	// Admin credentials: persisted (a dashboard change, or a previous first run)
	// beats configured, and a server told nothing generates its own rather than
	// falling back to the secret printed in the docs (issue #51).
	credSource, err := resolveAdminCredentials(cfg, store, auth)
	if err != nil {
		store.Close()
		return nil, err
	}
	switch credSource {
	case adminCredsFromStore:
		slog.Info("loaded persisted admin credentials")
	case adminCredsGenerated:
		generatedAdminSecret = cfg.Auth.AdminSecretKey
	default:
		warnPlaceholderSecret(cfg.Auth.AdminSecretKey)
	}

	// Initialize metrics collector
	mc := metrics.NewCollector(metaStore, engine)

	// Initialize activity log
	activityLog := api.NewActivityLog()

	// Initialize S3 handler
	s3h := s3.NewHandler(metaStore, engine, auth, cfg.Encryption.Enabled, cfg.Server.Domain, mc)
	// On a cluster each node sees only its own disk; quotas are held to the
	// stored usage the replicated metadata records instead.
	s3h.SetStoredUsageQuota(cfg.Cluster.Enabled)
	s3h.SetCopyIndex(copyIndex)
	s3h.SetSpaceGuard(space)
	s3h.SetPrivateEndpoints(cfg.Notifications.AllowPrivateWebhooks, cfg.Lambda.AllowPrivateEndpoints)
	s3h.SetPerBucketMode(cfg.Encryption.PerBucket)
	if perBucketEngine != nil {
		s3h.SetSealProbe(perBucketEngine.ObjectSealed)
	}

	// Node write gate (drain): shared by the S3 handler (rejects object writes when
	// draining) and the admin API (toggles it). Starts writable.
	writable := &atomic.Bool{}
	writable.Store(true)
	s3h.SetWritableFlag(writable)
	// Defaults a bucket inherits when it sets no durability override (issue #39).
	s3h.SetDurabilityDefaults(cfg.Erasure.Enabled, cfg.Cluster.Placement.ReplicaCount)

	// Keep in-progress multipart upload metadata on the node-local store, not Raft.
	// All requests for an object route to the same owner node and its parts live on
	// that node's local disk, so replicating the metadata only added a
	// read-after-write lag that 404'd concurrent part uploads (issue #32). `store`
	// is the raw local store even when metaStore is the distributed one.
	s3h.SetLocalMultipartStore(store)

	// Cluster delete-reaper: after a delete, remove the object's data file from
	// every other node so an orphan copy left by a past ring/primary change doesn't
	// linger on disk (issue #34 layer 2). Best-effort + async — correctness already
	// comes from metadata being authoritative, this only reclaims disk. Every path
	// that removes object data must go through it, request-path or background sweep,
	// or the copies on the other nodes are stranded with no way to reach them
	// (issue #47).
	var reapOne func(bucket, key, versionID string)
	// For writers other than the S3 handler.
	var placement, pulledPlacement, migrationPlacement storage.Placement
	if clusterProxy != nil {
		reapSecret := cfg.Cluster.Secret
		reapSelf := cfg.Cluster.NodeID
		reapScheme := "http"
		if cfg.Server.TLS.Enabled {
			reapScheme = "https"
		}
		reapPost := func(u string, body []byte) {
			go func() {
				var rdr io.Reader
				if body != nil {
					rdr = bytes.NewReader(body)
				}
				req, err := http.NewRequest(http.MethodPost, u, rdr)
				if err != nil {
					return
				}
				if body != nil {
					req.Header.Set("Content-Type", "application/json")
				}
				if reapSecret != "" {
					req.Header.Set("X-Cluster-Secret", reapSecret)
				}
				if resp, err := reapClient.Do(req); err == nil {
					resp.Body.Close()
				}
			}()
		}
		reapOne = func(bucket, key, versionID string) {
			// No node has a file for it, and one that still runs 5.0.18 removed
			// the file of the object "a" for the marker "a/".
			if storage.NoVersionFile(key, versionID) {
				return
			}
			for id, addr := range clusterProxy.NodeAddrs() {
				if id == reapSelf || addr == "" {
					continue
				}
				u := reapScheme + "://" + addr + "/cluster/object-delete?bucket=" +
					url.QueryEscape(bucket) + "&key=" + url.QueryEscape(key)
				if versionID != "" {
					u += "&version=" + url.QueryEscape(versionID)
				}
				reapPost(u, nil)
			}
		}
		s3h.SetReplicaReaper(reapOne)
		// Multipart state is node-local (issue #32), so no single node knows about
		// every upload. Without these two hooks a bucket-level listing showed only
		// the ~1/N of uploads whose key hashed to the listing node, and an upload
		// stranded on its creating node by a ring change answered NoSuchUpload to
		// every abort forever (issue #47 bug B).
		s3h.SetMultipartPeerLister(func(bucket string) []metadata.MultipartUpload {
			return collectPeerUploads(clusterProxy.NodeAddrs(), reapSelf, reapScheme, reapSecret, bucket)
		})
		s3h.SetMultipartHolderFallback(func(w http.ResponseWriter, r *http.Request, uploadID string) bool {
			holder := findUploadHolder(clusterProxy.NodeAddrs(), reapSelf, reapScheme, reapSecret, uploadID)
			if holder == "" {
				return false // genuinely nowhere; the caller writes NoSuchUpload
			}
			clusterProxy.ForwardRequest(w, r, holder)
			return true
		})

		// One request per peer for the whole key list, not one per peer per key: a
		// Spark-style job deletes a thousand keys at a time (issue #47).
		s3h.SetReplicaReaperBatch(func(bucket string, keys []string) {
			body, err := json.Marshal(map[string]any{"bucket": bucket, "keys": keys})
			if err != nil {
				return
			}
			for id, addr := range clusterProxy.NodeAddrs() {
				if id == reapSelf || addr == "" {
					continue
				}
				reapPost(reapScheme+"://"+addr+"/cluster/object-delete-batch", body)
			}
		})

		// How many nodes hold each object. A bucket may ask for fewer copies than
		// the cluster default (scratch data) or more, so this is resolved per write
		// rather than fixed at startup, and stays installed even when the default is
		// 1 because a bucket can raise its own count above it (issue #39).
		defaultReplicas := cfg.Cluster.Placement.ReplicaCount
		replicasFor := func(bucket string) int {
			return metaStore.BucketDurability(bucket, cfg.Erasure.Enabled, defaultReplicas).ReplicaCount
		}
		if failoverProxy != nil {
			failoverProxy.SetReplicaPolicy(replicasFor)
		}
		if replicaRepairer != nil {
			replicaRepairer.SetReplicaPolicy(replicasFor)
			replicaRepairer.SetErasurePolicy(func(bucket string) bool {
				return metaStore.BucketDurability(bucket, cfg.Erasure.Enabled, defaultReplicas).ErasureEnabled
			})
		}

		// After a write, stream the object's data to the other nodes in its replica
		// set so a node loss doesn't make it unavailable (issue #37). Best-effort +
		// async — never blocks/fails the client write; GET failover already tries
		// replicas. Each peer is streamed from the engine (no whole-object buffering).
		{
			repSecret := cfg.Cluster.Secret
			repSelf := cfg.Cluster.NodeID
			repScheme := reapScheme
			localEngine := engine
			ring := clusterProxy.Ring()
			send := func(bucket, key, versionID, etag string, size int64, bulk *bulkCopies) {
				// With one copy there is something to send as well, when the
				// object was written on a node that is not to hold it.
				repCount := max(replicasFor(bucket), 1)
				addrs := clusterProxy.NodeAddrs()
				for _, id := range ring.GetNodes(bucket, key, repCount) {
					if id == repSelf {
						continue
					}
					addr := addrs[id]
					if addr == "" || bulk.skips(id, failoverProxy) {
						continue
					}
					bulk.start(func() {
						// The copy says which object it is (the write's ETag),
						// and the receiver stores it only while that is the
						// object its metadata names. A copy whose size is not
						// the write's (a newer write has replaced the file
						// here) is not sent: that write sends its own. An
						// SSE-C object is stored larger than its size.
						// This node's file must still be this write, by its
						// record, before and after it is opened: a later
						// overwrite here drops the record before writing, and
						// sends its own copy.
						if rec, _, ok := copyIndex.Entry(bucket, key, versionID); copyIndex.Working() && (!ok || rec != etag) {
							return
						}
						var reader storage.ReadSeekCloser
						var stored int64
						var err error
						if versionID == "" {
							reader, stored, err = localEngine.GetObject(bucket, key)
						} else {
							reader, stored, err = localEngine.GetObjectVersion(bucket, key, versionID)
						}
						if err != nil {
							return
						}
						defer reader.Close()
						if stored != size && !ssecStored(metaStore, bucket, key) {
							return
						}
						if rec, ok := copyIndex.Lookup(bucket, key, versionID, stored); copyIndex.Working() && (!ok || rec != etag) {
							return
						}
						u := repScheme + "://" + addr + "/cluster/replica-put?bucket=" +
							url.QueryEscape(bucket) + "&key=" + url.QueryEscape(key)
						if versionID != "" {
							u += "&version=" + url.QueryEscape(versionID)
						}
						ctx, body, stop := cluster.WithPatience(context.Background(), reader, replicaPatience)
						defer stop()
						req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, body)
						if err != nil {
							return
						}
						req.ContentLength = stored
						req.Header.Set(api.ReplicaETagHeader, etag)
						if repSecret != "" {
							req.Header.Set("X-Cluster-Secret", repSecret)
						}
						// Say whether this bucket is encrypted, so a node that has
						// not applied that config yet does not store the copy in
						// the clear.
						if encryptedNow(bucket) {
							req.Header.Set(api.BucketEncryptedHeader, "1")
						}
						resp, err := replClient.Do(req)
						if err != nil {
							bulk.failed(id, err)
							return
						}
						resp.Body.Close()
					})
				}
			}
			s3h.SetPlacementReplicator(func(bucket, key, versionID, etag string, size int64) {
				send(bucket, key, versionID, etag, size, nil)
			})
			placement = storage.Placement{Written: s3h.NoteWritten, Copy: s3h.ReplicatePlacement}
			// Writers with nobody to wait for, which store objects as fast as the disk
			// takes them, go on only as fast as the copies do.
			inBulk := func() storage.Placement {
				bulk := newBulkCopies()
				return storage.Placement{Written: s3h.NoteWritten, Copy: func(bucket, key, versionID, etag string, size int64) {
					send(bucket, key, versionID, etag, size, bulk)
				}}
			}
			pulledPlacement, migrationPlacement = inBulk(), inBulk()
		}
	}

	// Per-bucket encryption keys: when a master key is configured, opting a bucket
	// into SSE-S3 provisions a per-bucket data key (see
	// docs/design/per-bucket-encryption.md). Reuses the encryption master key as KEK.
	var keyMgr *bucketcrypto.Manager
	if mk, err := cfg.Encryption.KeyBytes(); err == nil && len(mk) == 32 {
		if km, kerr := bucketkeys.NewManager(metaStore, mk); kerr == nil {
			keyMgr = km
			bucketIsEncrypted = keyMgr.IsEncrypted
			s3h.SetKeyManager(keyMgr)
			if perBucketEngine != nil {
				perBucketEngine.SetManager(keyMgr) // activate per-bucket crypto in the data path
			}
			slog.Info("per-bucket encryption key management enabled")
		}
	}

	// Wire cluster proxy into S3 handler (use failover proxy if available)
	if failoverProxy != nil {
		s3h.SetClusterProxy(func(w http.ResponseWriter, r *http.Request, bucket, key string) bool {
			// A bucket listing must be answered by a node that has every committed
			// write applied, or a list right after a PUT misses the just-written key
			// on a lagging follower (issue #37: `mc stat` lists before it HEADs, so
			// this surfaced as a phantom read-after-write miss). Route listings to the
			// leader; object GET/HEAD keep owner routing + the per-key barrier.
			if requiresLeaderRead(r, bucket, key) {
				return failoverProxy.ForwardReadToLeader(w, r)
			}
			return failoverProxy.ForwardWithRetry(w, r, bucket, key)
		})
		// Last resort for a read whose metadata is here but whose data has not been
		// replicated to this node yet (issue #42).
		s3h.SetDataHolderFallback(failoverProxy.ForwardToDataHolder)
		s3h.SetCopyFetcher(copyFetcher(engine, clusterProxy.NodeAddrs, cfg))
	} else if clusterProxy != nil {
		s3h.SetClusterProxy(func(w http.ResponseWriter, r *http.Request, bucket, key string) bool {
			if requiresLeaderRead(r, bucket, key) {
				return clusterProxy.ForwardReadToLeader(w, r)
			}
			targetNode := clusterProxy.ShouldProxy(bucket, key)
			if targetNode == "" {
				return false
			}
			clusterProxy.ForwardRequest(w, r, targetNode)
			return true
		})
	}

	// Initialize access logger if enabled
	var accessLogger *accesslog.AccessLogger
	if cfg.Logging.Enabled {
		var err error
		accessLogger, err = accesslog.NewAccessLogger(cfg.Logging.FilePath)
		if err != nil {
			store.Close()
			return nil, fmt.Errorf("init access logger: %w", err)
		}
		slog.Info("access logging enabled", "path", cfg.Logging.FilePath)
	}

	// Wire activity recording from S3 handler to activity log + access logger
	s3h.SetActivityFunc(func(method, bucket, key string, status int, size int64, clientIP string) {
		// Skip browser noise
		if bucket == "favicon.ico" {
			return
		}
		now := time.Now().UTC()
		activityLog.Record(api.ActivityEntry{
			Time:     now,
			Method:   method,
			Bucket:   bucket,
			Key:      key,
			Status:   status,
			Size:     size,
			ClientIP: clientIP,
		})
		if accessLogger != nil {
			accessLogger.Log(accesslog.AccessEntry{
				Time:     now,
				Method:   method,
				Bucket:   bucket,
				Key:      key,
				Status:   status,
				Bytes:    size,
				ClientIP: clientIP,
			})
		}
	})

	// Wire audit trail recording
	s3h.SetAuditFunc(func(principal, userID, action, resource, effect, sourceIP string, statusCode int) {
		store.PutAuditEntry(metadata.AuditEntry{
			Time:       time.Now().UnixNano(),
			Principal:  principal,
			UserID:     userID,
			Action:     action,
			Resource:   resource,
			Effect:     effect,
			SourceIP:   sourceIP,
			StatusCode: statusCode,
		})
	})

	// Initialize notification dispatcher
	nc := cfg.Notifications
	notifyDispatcher := notify.NewDispatcher(metaStore, nc.MaxWorkers, nc.QueueSize, nc.TimeoutSecs, nc.MaxRetries)
	if nc.AllowPrivateWebhooks {
		notifyDispatcher.AllowPrivateWebhooks()
	}

	// Register notification backends
	if nc.Kafka.Enabled && len(nc.Kafka.Brokers) > 0 && nc.Kafka.Topic != "" {
		notifyDispatcher.AddBackend(notify.NewKafkaBackend(nc.Kafka.Brokers, nc.Kafka.Topic))
	}
	if nc.NATS.Enabled && nc.NATS.URL != "" && nc.NATS.Subject != "" {
		natsBackend, err := notify.NewNATSBackend(nc.NATS.URL, nc.NATS.Subject)
		if err != nil {
			slog.Warn("NATS backend failed to connect", "error", err)
		} else {
			notifyDispatcher.AddBackend(natsBackend)
		}
	}
	if nc.Redis.Enabled && nc.Redis.Addr != "" {
		notifyDispatcher.AddBackend(notify.NewRedisBackend(nc.Redis.Addr, nc.Redis.Channel, nc.Redis.ListKey))
	}
	if nc.AMQP.Enabled && nc.AMQP.URL != "" {
		notifyDispatcher.AddBackend(notify.NewAMQPBackend(nc.AMQP.URL, nc.AMQP.Exchange, nc.AMQP.RoutingKey))
	}
	if nc.Postgres.Enabled && nc.Postgres.ConnStr != "" {
		pgBackend, err := notify.NewPostgresBackend(nc.Postgres.ConnStr, nc.Postgres.Table)
		if err != nil {
			slog.Warn("PostgreSQL notification backend failed", "error", err)
		} else {
			notifyDispatcher.AddBackend(pgBackend)
		}
	}

	if nc.Elasticsearch.Enabled && nc.Elasticsearch.URL != "" {
		notifyDispatcher.AddBackend(notify.NewElasticsearchBackend(nc.Elasticsearch.URL, nc.Elasticsearch.Index))
		slog.Info("Elasticsearch notification backend enabled", "index", nc.Elasticsearch.Index)
	}

	// The dashboard's live event stream (/api/v1/events) reads from this bus.
	// Nothing published to it, so the stream answered 503 forever.
	eventBus := api.NewEventBus()
	// Kept on the server so dashboard writes use the same function.
	notifyFunc := func(eventType, bucket, key string, size int64, etag, versionID string) {
		notifyDispatcher.Dispatch(bucket, key, eventType, size, etag, versionID)
		eventBus.Publish(eventType, bucket, key, size, etag)
	}
	s3h.SetNotificationFunc(notifyFunc)

	// Initialize replication worker if enabled
	var replWorker *replication.Worker
	var biDirWorker *replication.BiDirectionalWorker
	// Shared so both the S3 handler and the dashboard API handler enqueue
	// replication events — dashboard uploads/deletes must replicate too (issue #10).
	var replicationFunc func(eventType, bucket, key string, size int64, etag, versionID string)
	var deleteClocks *replication.DeleteClocks // active-active only
	if cfg.Replication.Enabled && len(cfg.Replication.Peers) > 0 {
		// Register peer access keys so replication header is only trusted from peers
		var peerKeys []string
		for _, peer := range cfg.Replication.Peers {
			peerKeys = append(peerKeys, peer.AccessKey)
		}
		s3h.SetReplicationPeerKeys(peerKeys)

		if cfg.Replication.Mode == "active-active" {
			// Active-active bidirectional replication
			if cfg.Cluster.Enabled {
				slog.Warn("active-active on a cluster: of two concurrent writes to a key with versioning, sites may disagree on which is current until the next write; the highest-version-ID rule is off on clusters, where a lagging node could break it")
			}
			biDirWorker = replication.NewBiDirectionalWorker(metaStore, engine, cfg.Replication)
			biDirWorker.SetPlacement(pulledPlacement)
			changeLog := biDirWorker.ChangeLog()
			siteID := biDirWorker.SiteID()
			deleteClocks = &replication.DeleteClocks{}
			s3h.SetBeforeDelete(deleteClocks.Remember)
			replicationFunc = func(eventType, bucket, key string, size int64, etag, versionID string) {
				if versionID != "" {
					recordVersionChange(metaStore, changeLog, bucket, key, versionID)
					return
				}
				evtType := "put"
				if eventType == "s3:ObjectRemoved:Delete" {
					evtType = "delete"
				}
				if evtType == "delete" {
					changeLog.Record(bucket, key, evtType, etag, size, deleteClocks.Take(bucket, key, siteID))
					return
				}
				vc := replication.NewVectorClock()
				vc.Increment(siteID)
				// Also store the vector clock on the object metadata, unless the
				// key was written again since: that write records its own.
				func() {
					defer storage.LockCommit(bucket, key)()
					meta, err := metaStore.GetObjectMetaConsistent(bucket, key)
					known := err == nil
					if err != nil && !errors.Is(err, metadata.ErrRecordNotFound) {
						// Without the leader the clock here has to do. The change
						// must not be sent with one below the object's own: the
						// other site would skip it for good as an older one.
						meta, err = metaStore.GetObjectMeta(bucket, key)
					}
					if err != nil || meta == nil || meta.VersionID != "" {
						return
					}
					existingVC, _ := replication.ParseVectorClock(meta.VectorClock)
					vc = existingVC.Merge(vc)
					vc.Increment(siteID)
					if !known || meta.ETag != etag {
						return // not this write's record, or none to write back
					}
					meta.VectorClock = vc.Bytes()
					if err := metaStore.PutObjectMeta(*meta); err != nil {
						slog.Warn("active-active: could not record an object's clock", "bucket", bucket, "key", key, "error", err)
					}
				}()
				changeLog.Record(bucket, key, evtType, etag, size, vc)
			}
			slog.Info("active-active replication enabled",
				"site_id", siteID,
				"peers", len(cfg.Replication.Peers),
				"conflict_strategy", cfg.Replication.ConflictStrategy,
			)
		} else {
			// Traditional push-based replication
			// The local store, not the Raft-backed one: the queue is per node
			// (see raftscope.go). Acknowledging through Raft deleted events with
			// the same local ID on every other node.
			replWorker = replication.NewWorker(store, engine, cfg.Replication)
			replWorker.SetObjectStore(metaStore)
			replicationFunc = func(eventType, bucket, key string, size int64, etag, versionID string) {
				evtType := "put"
				if eventType == "s3:ObjectRemoved:Delete" {
					evtType = "delete"
				}
				for _, peer := range cfg.Replication.Peers {
					store.EnqueueReplication(metadata.ReplicationEvent{
						Type:      evtType,
						Bucket:    bucket,
						Key:       key,
						VersionID: versionID,
						ETag:      etag,
						Peer:      peer.Name,
						Size:      size,
					})
				}
			}
			slog.Info("push replication enabled", "peers", len(cfg.Replication.Peers), "interval_secs", cfg.Replication.ScanIntervalSecs)
		}
		s3h.SetReplicationFunc(replicationFunc)
	}

	// Build the search index. It is a full scan of the objects bucket, which on
	// a cold page cache is a random read per bolt leaf page: a 600 MB store on a
	// spinning disk once held startup for over five minutes here. Reading the
	// file through sequentially first turns that into a bandwidth-bound read of
	// a few seconds, after which the scan itself is quick. This warms the local
	// vaults3.db only: in a sharded cluster Build walks the per-shard meta.db
	// files, which are not prewarmed, so there the scan stays cold.
	prewarmStart := time.Now()
	if n, err := store.Prewarm(); err != nil {
		slog.Warn("metadata prewarm failed", "error", err)
	} else {
		slog.Info("metadata prewarmed", "bytes", n, "duration", time.Since(prewarmStart).Round(time.Millisecond))
	}
	searchIdx := search.NewIndex(metaStore, cfg.Memory.MaxSearchEntries)
	buildStart := time.Now()
	if err := searchIdx.Build(); err != nil {
		slog.Warn("search index build failed", "error", err)
	}
	slog.Info("search index ready", "objects", searchIdx.Count(), "duration", time.Since(buildStart).Round(time.Millisecond))
	if searchIdx.Truncated() {
		slog.Warn("search index truncated: more objects exist than memory.max_search_entries allows, so search results are incomplete",
			"max_search_entries", cfg.Memory.MaxSearchEntries)
	}

	// Optional vector / semantic-search add-on
	var vectorMgr *vector.Manager
	if cfg.Vector.Enabled && cfg.Vector.EmbeddingURL != "" {
		emb := vector.NewOpenAICompatEmbedder(cfg.Vector.EmbeddingURL, cfg.Vector.APIKey, cfg.Vector.Model, cfg.Vector.TimeoutSecs)
		vectorMgr = vector.NewManager(emb, vector.NewIndex(cfg.Vector.Dimensions, cfg.Vector.MaxVectors), cfg.Vector.IndexPath(cfg.Storage.MetadataDir))
		slog.Info("vector search enabled", "model", cfg.Vector.Model, "auto_index", cfg.Vector.AutoIndex, "vectors", vectorMgr.Count())
	}

	s3h.SetSearchUpdateFunc(func(eventType, bucket, key string) {
		if eventType == "delete" {
			searchIdx.Remove(bucket, key)
			if vectorMgr != nil {
				vectorMgr.Remove(bucket, key)
			}
			return
		}
		meta, err := store.GetObjectMeta(bucket, key)
		if err != nil {
			return
		}
		searchIdx.Update(bucket, key, *meta)
		// Auto-index for vector search runs off the request path (embedding is a
		// network call) and is strictly best-effort.
		if vectorMgr != nil && cfg.Vector.AutoIndex && shouldVectorIndex(cfg.Vector, key, meta) {
			go indexObjectVector(vectorMgr, engine, bucket, key, cfg.Vector)
		}
	})

	// Initialize scanner if enabled
	var scanWorker *scanner.Scanner
	if cfg.Scanner.Enabled && cfg.Scanner.WebhookURL != "" {
		scanWorker = scanner.NewScanner(metaStore, engine,
			cfg.Scanner.WebhookURL, cfg.Scanner.Workers,
			cfg.Scanner.TimeoutSecs, cfg.Scanner.QuarantineBucket,
			cfg.Scanner.FailClosed, cfg.Scanner.MaxScanSizeBytes, 256)
		scanWorker.SetReaper(reapOne)
		scanWorker.SetPlacement(placement)
		s3h.SetScanFunc(func(bucket, key string, size int64, versionID, etag string) {
			scanWorker.Scan(scanner.ScanJob{Bucket: bucket, Key: key, Size: size, VersionID: versionID, ETag: etag})
		})
	}

	// Initialize tiering if enabled
	var tieringMgr *tiering.Manager
	if coldFS != nil {
		tieringMgr = tiering.NewManager(metaStore, fs, coldFS, cfg.Tiering.MigrateAfterDays, cfg.Tiering.ScanIntervalSecs)
		s3h.SetColdRestorer(tieringMgr.MigrateToHot)
		s3h.SetColdPath(tieringMgr.ColdObjectPath)
		switch {
		case cfg.Cluster.Enabled:
			// Each node holds its own copies under records the nodes share, so
			// one node's move would mark the object cold for all of them.
			tieringMgr.DisableColdMoves("a cluster node cannot move an object's copies on the other nodes")
		case cfg.Erasure.Enabled:
			tieringMgr.DisableColdMoves("erasure coding stores objects as shards")
		case cfg.Packing.Enabled && !cfg.Encryption.Enabled: // packing is on (it is off with encryption or erasure)
			tieringMgr.DisableColdMoves("small-file packing stores objects inside volume files")
		}
		slog.Info("tiering enabled", "cold_dir", cfg.Tiering.ColdDataDir, "migrate_after_days", cfg.Tiering.MigrateAfterDays)
	}

	// Initialize backup scheduler if enabled
	var backupSched *backup.Scheduler
	if cfg.Backup.Enabled && len(cfg.Backup.Targets) > 0 {
		backupSched = backup.NewScheduler(metaStore, engine, cfg.Backup)
		slog.Info("backup enabled", "targets", len(cfg.Backup.Targets), "schedule", cfg.Backup.ScheduleCron)
	}

	// Initialize rate limiter if enabled
	var rateLimiter *ratelimit.Limiter
	if cfg.RateLimit.Enabled {
		rateLimiter = ratelimit.NewLimiter(
			cfg.RateLimit.RequestsPerSec, cfg.RateLimit.BurstSize,
			cfg.RateLimit.PerKeyRPS, cfg.RateLimit.PerKeyBurst,
		)
		s3h.SetRateLimiter(rateLimiter)
		slog.Info("rate limiting enabled",
			"ip_rps", cfg.RateLimit.RequestsPerSec, "ip_burst", cfg.RateLimit.BurstSize,
			"key_rps", cfg.RateLimit.PerKeyRPS, "key_burst", cfg.RateLimit.PerKeyBurst)
	}

	// Initialize lambda trigger manager if enabled
	var lambdaMgr *lambda.TriggerManager
	var lambdaFunc func(eventType, bucket, key string, size int64, etag, versionID string)
	if cfg.Lambda.Enabled {
		lambdaMgr = lambda.NewTriggerManager(metaStore, engine, cfg.Lambda)
		lambdaMgr.SetPlacement(placement)
		if cfg.Lambda.AllowPrivateEndpoints {
			lambdaMgr.AllowPrivateEndpoints(true)
		}
		lambdaFunc = func(eventType, bucket, key string, size int64, etag, versionID string) {
			lambdaMgr.Dispatch(bucket, key, eventType, size, etag, versionID)
		}
		s3h.SetLambdaFunc(lambdaFunc)
		slog.Info("lambda triggers enabled", "workers", cfg.Lambda.MaxWorkers, "queue_size", cfg.Lambda.QueueSize)
	}

	// Initialize batched access updater
	accessUpdater := metadata.NewAccessUpdater(metaStore, 30*time.Second)
	s3h.SetAccessUpdater(accessUpdater)

	// Initialize built-in IAM policies
	initBuiltinPolicies(store)

	return &Server{
		cfg:                  cfg,
		store:                store,
		copies:               copyIndex,
		space:                space,
		metaStore:            metaStore,
		engine:               engine,
		reapElsewhere:        reapOne,
		migrationPlacement:   migrationPlacement,
		keyMgr:               keyMgr,
		s3h:                  s3h,
		metrics:              mc,
		activity:             activityLog,
		accessLog:            accessLogger,
		notifyDisp:           notifyDispatcher,
		replWorker:           replWorker,
		biDirWorker:          biDirWorker,
		replicationFunc:      replicationFunc,
		notifyFunc:           notifyFunc,
		lambdaFunc:           lambdaFunc,
		deleteClocks:         deleteClocks,
		searchIndex:          searchIdx,
		eventBus:             eventBus,
		traceBus:             api.NewTraceBroadcaster(),
		vectorMgr:            vectorMgr,
		scanWorker:           scanWorker,
		tieringMgr:           tieringMgr,
		backupSched:          backupSched,
		rateLimiter:          rateLimiter,
		lambdaMgr:            lambdaMgr,
		accessUpdater:        accessUpdater,
		clusterNode:          clusterNode,
		clusterProxy:         clusterProxy,
		generatedAdminSecret: generatedAdminSecret,
		shardService:         shardService,
		shardRuntime:         shardRuntime,
		shardRouter:          shardRouter,
		failoverProxy:        failoverProxy,
		failureDetector:      failureDetector,
		rebalancer:           rebalancer,
		replicaRepairer:      replicaRepairer,
		writable:             writable,
		ecHealer:             ecHealer,
		s3Auth:               auth,
	}, nil
}

// dashboardEventHooks is the part of the API handler wireDashboardEvents sets.
type dashboardEventHooks interface {
	SetNotificationFunc(api.ReplicationFunc)
	SetLambdaFunc(api.ReplicationFunc)
}

// wireDashboardEvents gives dashboard uploads and rollbacks the event
// notifications and lambda triggers an S3 PUT has. They sent and ran none
// before, so a webhook or function meant for every new file missed those.
func (s *Server) wireDashboardEvents(h dashboardEventHooks) {
	if s.notifyFunc != nil {
		h.SetNotificationFunc(s.notifyFunc)
	}
	if s.lambdaFunc != nil {
		h.SetLambdaFunc(s.lambdaFunc)
	}
}

// Run starts the server and blocks until shutdown signal is received.
// It handles graceful shutdown with a configurable timeout.
func (s *Server) Run() error {
	addr := s.cfg.ListenAddr()

	// Dashboard API
	apiHandler := api.NewAPIHandler(s.metaStore, s.engine, s.metrics, s.cfg, s.activity)
	apiHandler.SetS3Authenticator(s.s3Auth)
	apiHandler.SetCopyIndex(s.copies)
	apiHandler.SetSpaceGuard(s.space)
	apiHandler.SetAllowPrivateLambda(s.cfg.Lambda.AllowPrivateEndpoints)
	// Graph the measured physical footprint next to the logical size, so growth
	// that never shows up in object bytes (old versions, replicas, Raft logs) is
	// visible in Prometheus and not just in the dashboard (issue #43).
	s.metrics.SetDiskUsage(apiHandler.DiskUsage)
	// Share the node write gate so the admin drain/undrain endpoints toggle the
	// same flag the S3 handler enforces.
	apiHandler.SetWritable(s.writable)
	apiHandler.SetStoredUsageQuota(s.cfg.Cluster.Enabled)
	apiHandler.SetSearchIndex(s.searchIndex)
	apiHandler.SetEventBus(s.eventBus)
	apiHandler.SetTraceBroadcaster(s.traceBus)
	if LogBroadcaster != nil {
		apiHandler.SetLogBroadcaster(LogBroadcaster)
	}
	migrator := newMigrator(s.cfg, s.metaStore, s.engine)
	migrator.SetPlacement(s.migrationPlacement)
	apiHandler.SetMigrator(migrator)
	snapshots := snapshot.NewManager(s.metaStore)
	if s.replicationFunc != nil {
		// A restore re-points keys and writes delete markers in metadata only:
		// the other sites hear of it like any other write.
		snapshots.SetChangeFunc(s.replicationFunc)
	}
	apiHandler.SetSnapshotManager(snapshots)
	// Per-bucket encryption controls (enable/rotate/shred) for the dashboard share
	// the SAME manager as the engine, so a shred evicts the live key cache too.
	if s.keyMgr != nil {
		apiHandler.SetKeyManager(s.keyMgr)
	}
	s.wireDashboardEvents(apiHandler)
	if s.replicationFunc != nil {
		apiHandler.SetReplicationFunc(s.replicationFunc)
		if s.deleteClocks != nil {
			apiHandler.SetBeforeDelete(s.deleteClocks.Remember)
		}
	}
	// Cluster object routing: dashboard uploads place each file on its hash owner,
	// and downloads/deletes proxy to the owner — so dashboard data is consistent
	// with the S3 path across the cluster.
	if s.failoverProxy != nil && s.clusterProxy != nil {
		apiHandler.SetClusterRouting(
			func(w http.ResponseWriter, r *http.Request, bucket, key string) bool {
				if cluster.IsProxied(r) {
					return false // the node that sent it on chose this one
				}
				r.Header.Set(api.ForwardedConsoleHeader, "1")
				return s.failoverProxy.ForwardWithRetry(w, r, bucket, key)
			},
			s.failoverProxy.UploadTargets,
		)
		apiHandler.SetObjectOpener(s.s3h.OpenObjectData)
		apiHandler.SetPlacementReplicator(s.s3h.ReplicatePlacement)
		apiHandler.SetReplicaReaper(s.reapElsewhere)
		// Cluster-wide capacity rollup: this node aggregates every node's
		// /api/v1/system for the mc-admin-info style view.
		apiHandler.SetClusterInfo(s.cfg.Cluster.NodeID, s.clusterProxy.NodeAddrs, s.cfg.Cluster.Secret)
	}
	// In-progress multipart state is node-local (issue #32), so the orphan reclaim
	// must ask the local store whether an upload still exists rather than the
	// Raft-backed one, which never sees it.
	apiHandler.SetLocalStore(s.store)
	// The console signing key: random, per installation, persisted. Installed
	// before the handler serves anything (issue: security assessment finding 5).
	if key, err := resolveJWTSigningKey(s.store); err != nil {
		slog.Error("could not load the console signing key, sessions will not survive a restart", "error", err)
	} else {
		apiHandler.SetJWTSigningKey(key)
		apiHandler.SetJWTKeyStore(s.store)
	}
	// Cluster membership + rebalance operations for the admin API / vaults3-cli.
	if s.clusterNode != nil {
		apiHandler.SetClusterController(
			clusterControllerAdapter{n: s.clusterNode, rt: s.shardRuntime},
			func() {
				if s.rebalancer != nil {
					s.rebalancer.Trigger()
				}
			},
			func() bool { return s.rebalancer != nil && s.rebalancer.IsRunning() },
		)
	}

	// Update checker (notifier always; auto-apply only if explicitly enabled).
	updater := selfupdate.New(Version)
	apiHandler.SetUpdater(updater)
	if s.cfg.AutoUpdate.Enabled {
		go s.runUpdateChecker(updater)
	}
	if s.vectorMgr != nil {
		apiHandler.SetVectorManager(s.vectorMgr)
		// Persist the vector index periodically so embeddings survive restarts.
		go func() {
			t := time.NewTicker(2 * time.Minute)
			defer t.Stop()
			for range t.C {
				if err := s.vectorMgr.Save(); err != nil {
					slog.Warn("vector: periodic save failed", "error", err)
				}
			}
		}()
	}
	if s.scanWorker != nil {
		apiHandler.SetScanner(s.scanWorker)
	}
	if s.tieringMgr != nil {
		apiHandler.SetTieringManager(s.tieringMgr)
	}
	if s.clusterProxy != nil {
		scheme := "http"
		if s.cfg.Server.TLS.Enabled {
			scheme = "https"
		}
		// Resolve a peer ID against our own membership so replica pull never
		// takes an address from the caller.
		apiHandler.SetPeerResolver(scheme, func(nodeID string) string {
			return s.clusterProxy.NodeAddrs()[nodeID]
		})
		// A replica must be stored the way its source stored it. This node's own
		// view of a bucket's encryption config arrives by Raft and can still be
		// behind, so the write paths consult it and, when the sender disagrees,
		// wait for it to catch up rather than storing the copy in the clear.
		if s.clusterNode != nil {
			node := s.clusterNode
			s.s3h.SetClusterConverge(func() []string {
				start := time.Now()
				lagging := node.WaitForClusterApply(10 * time.Second)
				slog.Info("waited for the cluster to apply a bucket encryption change",
					"waited", time.Since(start).Round(time.Millisecond),
					"unconfirmed", lagging)
				return lagging
			})
		}
		apiHandler.SetBucketCryptoGuard(
			func(bucket string) bool { return s.keyMgr != nil && s.keyMgr.IsEncrypted(bucket) },
			func() error {
				if s.clusterNode == nil {
					return nil
				}
				return s.clusterNode.ReadBarrier(5 * time.Second)
			},
		)
	}
	if s.replicaRepairer != nil {
		apiHandler.SetReplicaRepair(
			s.replicaRepairer.Trigger,
			func() any { return s.replicaRepairer.Status() },
		)
	}
	if s.ecHealer != nil {
		apiHandler.SetHealer(s.ecHealer)
	}
	if s.backupSched != nil {
		apiHandler.SetBackupScheduler(s.backupSched)
	}
	if s.rateLimiter != nil {
		apiHandler.SetRateLimiter(s.rateLimiter)
	}

	// Wire OIDC validator if enabled
	if s.cfg.OIDC.Enabled && s.cfg.OIDC.IssuerURL != "" {
		if err := validateExternalURL(s.cfg.OIDC.IssuerURL); err != nil {
			slog.Warn("OIDC issuer URL rejected", "url", s.cfg.OIDC.IssuerURL, "error", err)
		} else {
			oidcValidator, err := api.NewOIDCValidator(
				s.cfg.OIDC.IssuerURL,
				s.cfg.OIDC.ClientID,
				s.cfg.OIDC.AllowedDomains,
				s.cfg.OIDC.JWKSCacheSecs,
			)
			if err != nil {
				slog.Warn("OIDC setup failed", "error", err)
			} else {
				oidcValidator.SetClientSecret(s.cfg.OIDC.ClientSecret)
				oidcValidator.SetScopes(s.cfg.OIDC.Scopes)
				// Seal login state with a key every node derives identically, so a
				// login started on one node can finish on another behind a load
				// balancer.
				oidcValidator.SetStateKey(s.cfg.Auth.AdminSecretKey)
				apiHandler.SetOIDCValidator(oidcValidator)
				slog.Info("OIDC enabled",
					"issuer", s.cfg.OIDC.IssuerURL,
					"flow", apiHandler.OIDCFlow(),
					"confidential_client", s.cfg.OIDC.ClientSecret != "",
					"scopes", oidcValidator.Scopes(),
				)
			}
		}
	}

	// When ConsolePort is set, the dashboard (Web UI) + its API move to a separate
	// listener (issue #18) so the S3 API and the console can have independent ports,
	// network rules, and TLS. Otherwise everything is served on the main port.
	splitConsole := s.cfg.Server.ConsolePort > 0 && s.cfg.Server.ConsolePort != s.cfg.Server.Port

	mux := http.NewServeMux()
	// Kubernetes waits 5s for a probe (values.yaml timeoutSeconds), so the
	// store gets 3s to answer.
	probe := newStoreProbe(func() error { _, err := s.store.ListBuckets(); return err }, 3*time.Second)
	mux.HandleFunc("/health", healthHandler(s.metrics.StartTime(), probe))
	mux.HandleFunc("/ready", readyHandler(probe))
	// Metrics carry per-bucket names, object counts and sizes, which is the same
	// inventory ListBuckets requires credentials for. Unauthenticated scrapes get
	// the process-level series with those labels dropped, unless the operator has
	// deliberately opened them up (security assessment finding 10).
	mux.Handle("/metrics", s.metricsHandler())
	if !splitConsole {
		mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/dashboard/favicon.svg", http.StatusMovedPermanently)
		})
		mux.Handle("/api/v1/", s.forwardedClient(middleware.Compress(apiHandler)))
		mux.Handle("/dashboard/", middleware.Compress(dashboard.Handler(s.cfg.Server.BasePath, s.cfg.Server.TrustForwardedPrefix)))
	}

	if splitConsole && s.clusterNode != nil {
		// The other nodes know this one by its S3 port.
		mux.Handle("/api/v1/", s.consoleFromPeers(middleware.Compress(apiHandler), s.s3h))
		mux.Handle("/api/v1", s.forwardedClient(s.s3h)) // or the mux redirects the object "v1" to "v1/"
	}

	// Register pprof endpoints when debug mode is enabled
	if s.cfg.Debug {
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		slog.Info("pprof debug endpoints enabled at /debug/pprof/")
	}

	// Register cluster endpoints if enabled
	if s.clusterNode != nil {
		mux.HandleFunc("/cluster/status", s.clusterNode.StatusHandler())
		// Read-only ownership probe (issue #37 diagnosis): from THIS pod's view, who
		// owns a key, where a request would route, and whether this pod holds the
		// key's metadata/data locally. curl it against every pod for the same key: if
		// they disagree on "owner", the placement ring is inconsistent across pods
		// (the read-after-write miss cause); if they agree but the owner lacks data,
		// it's placement; if only metadata lags, it's replication.
		ownershipHandler := func(w http.ResponseWriter, r *http.Request) {
			// Reveals object existence + cluster topology, and this is the public S3
			// port, so require the cluster secret when one is configured.
			// Fails closed: an unset secret refuses, it does not wave the request
			// through (security assessment finding 7).
			if !cluster.FromPeer(r, s.cfg.Cluster.Secret) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			if s.clusterProxy == nil {
				http.Error(w, "cluster proxy not initialized", http.StatusServiceUnavailable)
				return
			}
			bucket := r.URL.Query().Get("bucket")
			key := r.URL.Query().Get("key")
			// Path-style fallback so a trailing slash or LB path-rewrite can't route
			// this to the S3 handler: /cluster/ownership/<bucket>/<key...>.
			if bucket == "" {
				rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/cluster/ownership"), "/")
				if i := strings.IndexByte(rest, '/'); i >= 0 {
					bucket, key = rest[:i], rest[i+1:]
				} else {
					bucket = rest
				}
			}
			ring := s.clusterProxy.Ring()
			rc := s.clusterProxy.Placement().ReplicaCount
			if rc < 1 {
				rc = 1
			}
			owner := ring.GetNode(bucket, key)
			would := ""
			if s.failoverProxy != nil {
				would = s.failoverProxy.ShouldProxy(bucket, key)
			}
			metaLocal := false
			if m, _ := s.metaStore.GetObjectMeta(bucket, key); m != nil {
				metaLocal = true
			}
			dataLocal := false
			if rd, _, err := s.engine.GetObject(bucket, key); err == nil {
				dataLocal = true
				rd.Close()
			}
			jarr := func(ss []string) string {
				var b strings.Builder
				b.WriteByte('[')
				for i, x := range ss {
					if i > 0 {
						b.WriteByte(',')
					}
					fmt.Fprintf(&b, "%q", x)
				}
				b.WriteByte(']')
				return b.String()
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, "{\"node\":%q,\"owner\":%q,\"self_is_owner\":%v,\"holders\":%s,\"would_proxy_to\":%q,\"meta_present_local\":%v,\"data_present_local\":%v,\"ring_members\":%s}\n",
				s.cfg.Cluster.NodeID, owner, owner == s.cfg.Cluster.NodeID, jarr(ring.GetNodes(bucket, key, rc)), would, metaLocal, dataLocal, jarr(ring.Nodes()))
		}
		// Register the exact path AND the subtree, so a trailing slash or a
		// path-style call (/cluster/ownership/<bucket>/<key>) still reaches this
		// handler instead of falling through to the S3 bucket handler.
		mux.HandleFunc("/cluster/ownership", ownershipHandler)
		mux.HandleFunc("/cluster/ownership/", ownershipHandler)
		mux.HandleFunc("/cluster/admin-credentials", apiHandler.ClusterCredentialsHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/console-session", apiHandler.ClusterConsoleSessionHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/sysinfo", apiHandler.ClusterSysInfoHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/reclaim", apiHandler.ClusterReclaimHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/multipart-list", apiHandler.ClusterMultipartListHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/multipart-find", apiHandler.ClusterMultipartFindHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/readindex", s.clusterNode.ReadIndexHandler())
		mux.HandleFunc("/cluster/drain", apiHandler.ClusterDrainHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/object-delete", apiHandler.ClusterObjectDeleteHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/object-delete-batch", apiHandler.ClusterObjectDeleteBatchHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/replica-put", apiHandler.ClusterReplicaPutHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/replica-get", apiHandler.ClusterReplicaGetHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/replica-pull", apiHandler.ClusterReplicaPullHandler(s.cfg.Cluster.Secret))
		mux.HandleFunc("/cluster/join", s.clusterNode.JoinHandler())
		mux.HandleFunc("/cluster/leave", s.clusterNode.LeaveHandler())
		mux.HandleFunc("/cluster/apply", s.clusterNode.ApplyHandler())
		if s.shardRouter != nil {
			mux.HandleFunc("/cluster/shard-call", s.shardRouter.CallHandler())
			mux.HandleFunc("/cluster/shard-apply", s.shardRouter.ApplyHandler())
		}
		slog.Info("cluster endpoints registered", "paths", []string{"/cluster/status", "/cluster/sysinfo", "/cluster/join", "/cluster/leave", "/cluster/apply"})
	}

	// Register bidirectional replication sync endpoint
	if s.biDirWorker != nil {
		// Authenticated with SigV4 by any valid key, whose answer is limited to
		// the changes it may list and read, or with the cluster secret
		// (requireReplicationPeer). It used to be anonymous on
		// the public port and returns the full change log: every bucket name,
		// object key, ETag and size written since replication was enabled
		// (security assessment finding 9).
		mux.HandleFunc("/_replication/sync", s.requireReplicationPeer(s.biDirWorker.HandleSyncRequest))
		slog.Info("bidirectional replication sync endpoint registered", "path", "/_replication/sync")
	}

	// A request forwarded by another node arrives from that node's address.
	// The middleware restores the client's own address for IP rules, rate
	// limiting, aws:SourceIp and the audit log, but only when the forwarding
	// request proves it with the cluster secret.
	mux.Handle("/", s.forwardedClient(s.s3h))

	// Wrap mux with middleware: panic recovery (outermost) → security headers → request ID → latency → mux
	var handler http.Handler = mux
	if s.traceBus != nil {
		handler = traceRequests(s.traceBus, handler)
	}
	handler = middleware.Latency(s.metrics, handler)
	handler = middleware.RequestID(handler)
	handler = middleware.SecurityHeaders(handler)
	handler = trustedProxies(s.cfg.Server.TrustedProxies, handler)
	handler = middleware.PanicRecovery(handler)
	if !splitConsole {
		handler = signInDeadline(handler) // the dashboard API is on this listener
	}
	handler = policyPostDeadline(!splitConsole, handler)

	httpServer := newHTTPServer(addr, handler)
	// Live streams only end when their client leaves, so end them as soon as
	// shutdown starts, or one open stream holds the restart for the whole
	// shutdown timeout.
	httpServer.RegisterOnShutdown(apiHandler.CloseStreams)

	// Log startup info
	scheme := "http"
	if s.cfg.Server.TLS.Enabled {
		scheme = "https"
	}
	dashURL := fmt.Sprintf("%s://%s/dashboard/", scheme, displayHost(addr))
	if splitConsole {
		caddr := s.cfg.Server.ConsoleAddress
		if caddr == "" {
			caddr = s.cfg.Server.Address
		}
		dashURL = fmt.Sprintf("%s://%s/dashboard/", scheme,
			displayHost(fmt.Sprintf("%s:%d", caddr, s.cfg.Server.ConsolePort)))
	}
	slog.Info("VaultS3 starting",
		"addr", addr,
		"data_dir", s.cfg.Storage.DataDir,
		"metadata_dir", s.cfg.Storage.MetadataDir,
		"dashboard", dashURL,
	)
	// A first run shows the secret it minted, once, where an operator will see it.
	if s.generatedAdminSecret != "" {
		announceAdminCredentials(s.cfg.Auth.AdminAccessKey, s.generatedAdminSecret, dashURL)
	}
	warnPlaceholderSecret(s.cfg.Auth.AdminSecretKey)
	if s.cfg.Encryption.Enabled {
		slog.Info("encryption enabled", "algorithm", "AES-256-GCM")
	}
	if s.cfg.Server.Domain != "" {
		slog.Info("virtual-hosted URLs enabled", "domain", s.cfg.Server.Domain)
	}
	if s.cfg.Server.TLS.Enabled {
		slog.Info("TLS enabled", "cert", s.cfg.Server.TLS.CertFile, "key", s.cfg.Server.TLS.KeyFile)
	}

	// Apply Go memory limit if configured
	if s.cfg.Memory.GoMemLimitMB > 0 {
		limit := int64(s.cfg.Memory.GoMemLimitMB) * 1024 * 1024
		debug.SetMemoryLimit(limit)
		slog.Info("memory limit set", "mb", s.cfg.Memory.GoMemLimitMB)
	}

	// Start batched access updater
	// Run returns before the caller closes the store, so the updater's last
	// flush has to finish first. Cancelling it only in a defer let that flush
	// race the store's Close, and the final batch of access times was lost.
	updaterCtx, updaterCancel := context.WithCancel(context.Background())
	updaterDone := make(chan struct{})
	go func() {
		s.accessUpdater.Run(updaterCtx)
		close(updaterDone)
	}()
	defer func() {
		updaterCancel()
		select {
		case <-updaterDone:
		case <-time.After(10 * time.Second):
			slog.Warn("access-time updater did not finish its last flush in time")
		}
	}()

	// Start lifecycle worker
	lcCtx, lcCancel := context.WithCancel(context.Background())
	defer lcCancel()
	lcWorker := lifecycle.NewWorker(s.metaStore, s.engine, s.cfg.Lifecycle.ScanIntervalSecs, s.cfg.Security.AuditRetentionDays)
	// Expiry removes the metadata through Raft, so the first node to sweep hides the
	// object from every other node's next sweep; without reaping, their copies of the
	// data are stranded forever (issue #47).
	lcWorker.SetReaper(s.reapElsewhere)
	go lcWorker.Run(lcCtx)
	slog.Info("lifecycle worker started", "interval_secs", s.cfg.Lifecycle.ScanIntervalSecs)

	// Start notification dispatcher
	notifyCtx, notifyCancel := context.WithCancel(context.Background())
	defer notifyCancel()
	s.notifyDisp.Start(notifyCtx)
	slog.Info("notifications started", "workers", s.cfg.Notifications.MaxWorkers, "queue_size", s.cfg.Notifications.QueueSize)

	// Start replication worker if enabled
	if s.replWorker != nil {
		replCtx, replCancel := context.WithCancel(context.Background())
		defer replCancel()
		go s.replWorker.Run(replCtx)
	}

	// Start bidirectional replication if enabled
	if s.biDirWorker != nil {
		biDirCtx, biDirCancel := context.WithCancel(context.Background())
		defer biDirCancel()
		go s.biDirWorker.Run(biDirCtx)
	}

	// Start scanner workers if enabled
	if s.scanWorker != nil {
		scanCtx, scanCancel := context.WithCancel(context.Background())
		defer scanCancel()
		s.scanWorker.Start(scanCtx, s.cfg.Scanner.Workers)
	}

	// Start tiering manager if enabled. Its scan moves objects not read for
	// migrate_after_days to the cold tier, which the engine stack reads through
	// (storage.ColdTier).
	if s.tieringMgr != nil {
		tierCtx, tierCancel := context.WithCancel(context.Background())
		defer tierCancel()
		go s.tieringMgr.Run(tierCtx)
	}

	// Watch the free disk space (storage.min_free_mb).
	spaceCtx, spaceCancel := context.WithCancel(context.Background())
	defer spaceCancel()
	go s.space.Run(spaceCtx, 5*time.Second)

	// Start lambda trigger manager if enabled
	if s.lambdaMgr != nil {
		lambdaCtx, lambdaCancel := context.WithCancel(context.Background())
		defer lambdaCancel()
		s.lambdaMgr.Start(lambdaCtx)
		apiHandler.SetLambdaManager(s.lambdaMgr)
	}

	// Start failure detector if cluster is enabled
	if s.failureDetector != nil {
		detCtx, detCancel := context.WithCancel(context.Background())
		defer detCancel()
		go s.failureDetector.Run(detCtx)
	}

	// Start replica repair if clustering is enabled
	if s.replicaRepairer != nil {
		repCtx, repCancel := context.WithCancel(context.Background())
		defer repCancel()
		go s.replicaRepairer.Run(repCtx)
	}

	// Start erasure healer if enabled
	if s.ecHealer != nil {
		ecCtx, ecCancel := context.WithCancel(context.Background())
		defer ecCancel()
		go s.ecHealer.Run(ecCtx)
	}

	// Announce this node's current address to the cluster (every node, including
	// the bootstrap one). Runs in the background, retrying until the leader
	// accepts — so pod start order doesn't matter and a restart with a new pod IP
	// self-heals.
	if s.clusterNode != nil && s.cfg.Cluster.JoinAddr != "" {
		joinCtx, joinCancel := context.WithCancel(context.Background())
		defer joinCancel()
		go s.clusterNode.AutoJoin(joinCtx, s.cfg.Cluster.JoinAddr)
	}

	// Keep the data-placement ring in sync with live Raft membership. Without
	// this, auto-clustered nodes (which join dynamically, not via static config)
	// each see only themselves on the ring and place data inconsistently.
	if s.clusterProxy != nil {
		apiPort := s.cfg.Cluster.APIPort
		if apiPort == 0 {
			apiPort = s.cfg.Server.Port
		}
		syncCtx, syncCancel := context.WithCancel(context.Background())
		defer syncCancel()
		go s.clusterProxy.RunMembershipSync(syncCtx, apiPort)
	}

	// Create the metadata shard assignment once the cluster has settled, then keep
	// this node's shard groups and their memberships in step with it. Not started
	// at all unless metadata sharding is configured.
	if s.shardService != nil {
		shardCtx, shardCancel := context.WithCancel(context.Background())
		defer shardCancel()
		go s.shardService.Run(shardCtx)
	}

	// Start backup scheduler if enabled
	if s.backupSched != nil {
		backupCtx, backupCancel := context.WithCancel(context.Background())
		defer backupCancel()
		go s.backupSched.Run(backupCtx)
	}

	// Pre-create the buckets listed in storage.default_buckets /
	// VAULTS3_DEFAULT_BUCKETS (issue #45). Deliberately ahead of every listener:
	// on a single node this finishes before anything can be served, so a client
	// never sees the server accepting requests without the buckets it declared.
	// (Clustered, it returns immediately and finishes in the background — the
	// Raft write it needs cannot commit until the cluster has a leader.)
	bucketErrCh := make(chan error, 1)
	if err := s.startDefaultBuckets(bucketErrCh); err != nil {
		return err
	}

	// Start separate inter-node listener if configured
	var interNodeServer *http.Server
	if s.cfg.Server.InterNodePort > 0 && s.clusterNode != nil {
		interNodeAddr := fmt.Sprintf("%s:%d", s.cfg.Server.InterNodeAddress, s.cfg.Server.InterNodePort)
		interNodeMux := http.NewServeMux()
		interNodeMux.HandleFunc("/cluster/status", s.clusterNode.StatusHandler())
		interNodeMux.HandleFunc("/cluster/admin-credentials", apiHandler.ClusterCredentialsHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/console-session", apiHandler.ClusterConsoleSessionHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/sysinfo", apiHandler.ClusterSysInfoHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/reclaim", apiHandler.ClusterReclaimHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/multipart-list", apiHandler.ClusterMultipartListHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/multipart-find", apiHandler.ClusterMultipartFindHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/readindex", s.clusterNode.ReadIndexHandler())
		interNodeMux.HandleFunc("/cluster/drain", apiHandler.ClusterDrainHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/object-delete", apiHandler.ClusterObjectDeleteHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/object-delete-batch", apiHandler.ClusterObjectDeleteBatchHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/replica-put", apiHandler.ClusterReplicaPutHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/replica-get", apiHandler.ClusterReplicaGetHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/replica-pull", apiHandler.ClusterReplicaPullHandler(s.cfg.Cluster.Secret))
		interNodeMux.HandleFunc("/cluster/join", s.clusterNode.JoinHandler())
		interNodeMux.HandleFunc("/cluster/leave", s.clusterNode.LeaveHandler())
		interNodeMux.HandleFunc("/cluster/apply", s.clusterNode.ApplyHandler())
		if s.shardRouter != nil {
			interNodeMux.HandleFunc("/cluster/shard-call", s.shardRouter.CallHandler())
			interNodeMux.HandleFunc("/cluster/shard-apply", s.shardRouter.ApplyHandler())
		}
		if s.biDirWorker != nil {
			// Authenticated exactly as on the public port.
			// This listener registered the bare handler, so anyone who could reach
			// internode_port could read the whole change log: every bucket, key,
			// ETag and size (security assessment finding 9, on the second door).
			interNodeMux.HandleFunc("/_replication/sync", s.requireReplicationPeer(s.biDirWorker.HandleSyncRequest))
		}
		interNodeServer = newHTTPServer(interNodeAddr, interNodeMux)
		go func() {
			slog.Info("inter-node listener started", "addr", interNodeAddr)
			// The inter-node listener was always plain HTTP, even with TLS on.
			// Peers now call it with https when TLS is enabled.
			var err error
			if s.cfg.Server.TLS.Enabled {
				err = interNodeServer.ListenAndServeTLS(s.cfg.Server.TLS.CertFile, s.cfg.Server.TLS.KeyFile)
			} else {
				err = interNodeServer.ListenAndServe()
			}
			if err != nil && err != http.ErrServerClosed {
				slog.Error("inter-node listener error", "error", err)
			}
		}()
	}

	// Start the separate console (dashboard) listener if configured (issue #18).
	var consoleServer *http.Server
	if splitConsole {
		caddr := s.cfg.Server.ConsoleAddress
		if caddr == "" {
			caddr = s.cfg.Server.Address
		}
		consoleAddr := fmt.Sprintf("%s:%d", caddr, s.cfg.Server.ConsolePort)
		cmux := http.NewServeMux()
		cmux.HandleFunc("/health", healthHandler(s.metrics.StartTime(), probe))
		cmux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/dashboard/favicon.svg", http.StatusMovedPermanently)
		})
		cmux.Handle("/api/v1/", middleware.Compress(apiHandler))
		cmux.Handle("/dashboard/", middleware.Compress(dashboard.Handler(s.cfg.Server.BasePath, s.cfg.Server.TrustForwardedPrefix)))
		cmux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/dashboard/", http.StatusFound)
		})
		var chandler http.Handler = cmux
		chandler = middleware.RequestID(chandler)
		chandler = middleware.SecurityHeaders(chandler)
		chandler = trustedProxies(s.cfg.Server.TrustedProxies, chandler)
		chandler = middleware.PanicRecovery(chandler)
		consoleServer = newHTTPServer(consoleAddr, signInDeadline(chandler))
		consoleServer.RegisterOnShutdown(apiHandler.CloseStreams)
		go func() {
			slog.Info("console (dashboard) listener started", "addr", consoleAddr)
			var err error
			if s.cfg.Server.TLS.Enabled {
				err = consoleServer.ListenAndServeTLS(s.cfg.Server.TLS.CertFile, s.cfg.Server.TLS.KeyFile)
			} else {
				err = consoleServer.ListenAndServe()
			}
			if err != nil && err != http.ErrServerClosed {
				slog.Error("console listener error", "error", err)
			}
		}()
	}

	// Start server in goroutine
	errCh := make(chan error, 1)
	go func() {
		if s.cfg.Server.TLS.Enabled {
			errCh <- httpServer.ListenAndServeTLS(s.cfg.Server.TLS.CertFile, s.cfg.Server.TLS.KeyFile)
		} else {
			errCh <- httpServer.ListenAndServe()
		}
	}()

	// Wait for signal or server error
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return fmt.Errorf("server error: %w", err)
	case err := <-bucketErrCh:
		return err
	case sig := <-sigCh:
		slog.Info("received signal, shutting down", "signal", sig)
	}

	// Graceful shutdown
	timeout := time.Duration(s.cfg.Server.ShutdownTimeoutSecs) * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if err := drainServers(ctx, timeout,
		namedServer{"s3", httpServer},
		namedServer{"inter-node", interNodeServer},
		namedServer{"console", consoleServer},
	); err != nil {
		return err
	}

	slog.Info("server stopped gracefully")
	return nil
}

// requiresLeaderRead reports whether a request is a bucket-wide read whose result
// depends on fully-replicated metadata, so it must be served by the Raft leader for
// read-your-writes consistency (issue #37). This covers object listings (ListObjects
// v1/v2, ListObjectVersions) and bucket sub-resource reads, all keyed at the bucket
// level (key == "") via GET. It deliberately excludes ListMultipartUploads
// (?uploads): in-progress multipart state is kept node-local alongside the part data
// (issue #32), so the leader is not authoritative for it and it keeps owner routing.
func requiresLeaderRead(r *http.Request, bucket, key string) bool {
	if bucket == "" || key != "" || r.Method != http.MethodGet {
		return false
	}
	if _, ok := r.URL.Query()["uploads"]; ok {
		return false
	}
	return true
}

// The built-in policy documents as shipped before 5.0.0. Requests used to be
// authorized under a handful of coarse actions (tagging, retention and ACL
// writes as s3:PutObject, multipart as s3:*, bucket configuration as
// s3:CreateBucket), so these were enough. With each request mapped to its own
// AWS action they no longer cover what their names promise: a ReadWriteAccess
// user could not tag an object or upload in parts.
const (
	oldReadOnlyAccess  = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject","s3:ListBucket","s3:ListAllMyBuckets","s3:GetBucketPolicy"],"Resource":["*"]}]}`
	oldReadWriteAccess = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject","s3:PutObject","s3:DeleteObject","s3:ListBucket","s3:ListAllMyBuckets"],"Resource":["*"]}]}`
)

func builtinPolicies() []metadata.IAMPolicy {
	return []metadata.IAMPolicy{
		{
			Name:     "ReadOnlyAccess",
			Document: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:Get*","s3:List*"],"Resource":["*"]}]}`,
		},
		{
			Name: "ReadWriteAccess",
			Document: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:Get*","s3:List*",` +
				`"s3:PutObject","s3:PutObjectTagging","s3:PutObjectVersionTagging","s3:PutObjectRetention","s3:PutObjectLegalHold","s3:PutObjectAcl",` +
				`"s3:DeleteObject","s3:DeleteObjectTagging","s3:DeleteObjectVersionTagging","s3:AbortMultipartUpload","s3:RestoreObject"],"Resource":["*"]}]}`,
		},
		{
			Name:     "FullAccess",
			Document: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["*"]}]}`,
		},
	}
}

func initBuiltinPolicies(store *metadata.Store) {
	old := map[string]string{"ReadOnlyAccess": oldReadOnlyAccess, "ReadWriteAccess": oldReadWriteAccess}
	for _, p := range builtinPolicies() {
		p.CreatedAt = time.Now().UTC()
		existing, err := store.GetIAMPolicy(p.Name)
		if err != nil {
			if err := store.CreateIAMPolicy(p); err != nil {
				slog.Warn("could not create built-in policy", "policy", p.Name, "error", err)
			}
			continue
		}
		// An installation still holding the document this release replaced
		// gets the new one. A document the operator edited is left alone.
		if existing.Document == old[p.Name] {
			existing.Document = p.Document
			if err := store.UpdateIAMPolicy(*existing); err != nil {
				slog.Warn("could not update built-in policy", "policy", p.Name, "error", err)
			} else {
				slog.Info("built-in policy updated for per-action authorization", "policy", p.Name)
			}
		}
	}
}

// validateExternalURL checks that a URL does not point to internal/metadata endpoints (SSRF prevention).
func validateExternalURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("URL scheme must be http or https")
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("URL must have a host")
	}
	if host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "0.0.0.0" {
		return fmt.Errorf("URL must not point to localhost")
	}
	if strings.HasPrefix(host, "169.254.") || host == "metadata.google.internal" {
		return fmt.Errorf("URL must not point to cloud metadata service")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsPrivate() {
			return fmt.Errorf("URL must not point to loopback, link-local, or private address")
		}
	}
	return nil
}

func (s *Server) Close() {
	// The index is saved every two minutes while running. Without a save here,
	// up to two minutes of embeddings were lost on every restart.
	if s.vectorMgr != nil {
		if err := s.vectorMgr.Save(); err != nil {
			slog.Warn("vector: final save failed", "error", err)
		}
	}
	if s.rebalancer != nil {
		s.rebalancer.Stop()
	}
	// Shard groups first: they take their stream layers from the mux the control
	// node owns, and the node closes that mux on shutdown.
	if s.shardRuntime != nil {
		s.shardRuntime.Close()
	}
	if s.clusterNode != nil {
		s.clusterNode.Shutdown()
	}
	if s.lambdaMgr != nil {
		s.lambdaMgr.Stop()
	}
	// Stopping the dispatcher closes the notification backends. It was never
	// called, so the Kafka writer's buffered messages were lost on shutdown.
	if s.notifyDisp != nil {
		s.notifyDisp.Stop()
	}
	if s.rateLimiter != nil {
		s.rateLimiter.Stop()
	}
	if s.accessLog != nil {
		s.accessLog.Close()
	}
	if s.store != nil {
		s.store.Close()
	}
	if s.copies != nil {
		_ = s.copies.Close()
	}
}

// newMigrator builds the "Migrate from S3" manager with the operator's choice
// on private sources. Without this a source on the operator's own network (a
// MinIO on the same Docker network, the LAN, localhost) was refused on every
// server, since nothing ever turned the allowance on.
func newMigrator(cfg *config.Config, store metadata.StoreAPI, engine storage.Engine) *migrate.Manager {
	m := migrate.NewManager(store, engine)
	if cfg.Migration.AllowPrivateSources {
		m.AllowPrivateSources(true)
		slog.Info("migration: sources at loopback and private addresses are allowed (migration.allow_private_sources)")
	}
	return m
}

// checkColdDirSeparate refuses a cold directory inside the data directory, or
// the other way round. The data directory is read as buckets of objects, so
// cold files under it would be seen as objects of a bucket named after the
// cold directory, with no metadata, and the reclaim scan deletes such files.
func checkColdDirSeparate(dataDir, coldDir string) error {
	d, err := resolvedPath(dataDir)
	if err != nil {
		return fmt.Errorf("tiering: data dir: %w", err)
	}
	c, err := resolvedPath(coldDir)
	if err != nil {
		return fmt.Errorf("tiering: cold_data_dir: %w", err)
	}
	if d == c || pathWithin(c, d) || pathWithin(d, c) {
		return fmt.Errorf("tiering: cold_data_dir %q must not be the data directory %q, inside it or contain it", coldDir, dataDir)
	}
	return nil
}

// resolvedPath is p made absolute with its symbolic links resolved, as far
// as it exists: a cold directory reached through a link into the data
// directory is inside it.
func resolvedPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	rest := ""
	for cur := abs; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func pathWithin(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// recordVersionChange puts a change in a bucket with versioning into the
// active-active change log: the version or delete marker it created, sent
// with its ID. A delete that names a version removes it for good and leaves
// no record: like S3 replication, that is not sent to the other sites, so a
// delete on one site cannot destroy another's versions. A null version
// (versioning suspended) has the same ID on every site, so it cannot be told
// apart and is not sent either.
func recordVersionChange(store metadata.StoreAPI, changeLog *replication.ChangeLog, bucket, key, versionID string) {
	if versionID == "null" {
		slog.Warn("active-active: a write with versioning suspended is not replicated", "bucket", bucket, "key", key)
		return
	}
	vm, err := store.GetObjectVersion(bucket, key, versionID)
	if err != nil || vm == nil {
		slog.Debug("active-active: a version delete is not replicated", "bucket", bucket, "key", key, "version", versionID)
		return
	}
	if err := changeLog.RecordVersion(*vm); err != nil {
		slog.Error("active-active: could not record a change", "bucket", bucket, "key", key, "version", versionID, "error", err)
	}
}

// versionOrderingFor reports whether the highest version ID is a key's
// current version (metadata.SetVersionOrdering): with active-active
// replication, so every site agrees whatever order versions arrive in, but
// not on a Raft cluster. There a node whose applied state lags takes a new
// write's ID from its own clock and a stale view of the key, so a later,
// acknowledged write could get the lower ID and stay noncurrent, and a node
// replaying its log under a different rule would end on another version.
func versionOrderingFor(cfg *config.Config) bool {
	return cfg.Replication.Enabled && len(cfg.Replication.Peers) > 0 &&
		cfg.Replication.Mode == "active-active" && !cfg.Cluster.Enabled
}

// ssecStored reports whether the current object is sealed with a customer
// key, so its stored size is not its size.
func ssecStored(store metadata.StoreAPI, bucket, key string) bool {
	m, err := store.GetObjectMeta(bucket, key)
	return err == nil && m != nil && m.SSECustomerKeyMD5 != ""
}
