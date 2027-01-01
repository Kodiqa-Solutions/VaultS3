package cluster

import (
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
)

// countingBody counts the bytes read from a request body, so the caller can
// tell whether a failed hop consumed any of it.
type countingBody struct {
	io.ReadCloser
	read atomic.Int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// FailoverProxy extends the basic Proxy with failure-aware routing.
// When the primary node is down, requests are forwarded to the next
// healthy replica in the hash ring.
type FailoverProxy struct {
	*Proxy
	detector *FailureDetector
	// replicasFor resolves a bucket's replica count, overriding the cluster
	// default when that bucket asks for a different level of protection.
	replicasFor func(bucket string) int
}

// NewFailoverProxy creates a failover-aware proxy.
//
// The detector is subscribed to the proxy's membership sync, so it probes the
// nodes the cluster has now, at the addresses they have now, rather than the set
// it was given at startup.
func NewFailoverProxy(proxy *Proxy, detector *FailureDetector) *FailoverProxy {
	if proxy != nil && detector != nil {
		proxy.setMembershipObserver(detector.Reconcile)
	}
	return &FailoverProxy{
		Proxy:    proxy,
		detector: detector,
	}
}

// ShouldProxy returns the target node for a request, accounting for failed nodes.
// Returns empty string if this node should handle the request locally.
//
// Only the first replica_count nodes on the ring actually hold an object's data.
// A read served by any other node returns a phantom "Object not found" for a live
// object, so we route strictly within that holder set — we do NOT widen it for
// failover, because a node outside it has nothing to serve (issue #37). This is the
// crux of the read-after-write miss: a healthy owner that a per-node failure
// detector has (possibly wrongly) marked down must NOT cause the read to be
// answered by a data-less node; it is forwarded to the owner regardless.
func (f *FailoverProxy) ShouldProxy(bucket, key string) string {
	if bucket == "" {
		return ""
	}

	holders := f.ring.GetNodes(bucket, key, f.dataReplicas(bucket))
	if len(holders) == 0 {
		return ""
	}
	selfID := f.node.NodeID()

	// If this node holds the data, serve locally.
	for _, nodeID := range holders {
		if nodeID == selfID {
			return ""
		}
	}

	// Forward to the first healthy holder.
	for _, nodeID := range holders {
		if f.detector == nil || !f.detector.IsNodeDown(nodeID) {
			return nodeID
		}
		slog.Debug("failover: holder marked down", "node_id", nodeID, "bucket", bucket, "key", key)
	}

	// Every holder is marked down. Forward to the primary owner anyway rather than
	// answering from this node (which has no data): the "down" may be a false
	// positive — in which case the read succeeds — and if the owner really is down,
	// an honest upstream error beats a misleading 404 (issue #37).
	slog.Warn("failover: all data holders marked down, forwarding to primary owner",
		"owner", holders[0], "bucket", bucket, "key", key)
	return holders[0]
}

// IsNodeDown reports a node the failure detector has given up on.
func (f *FailoverProxy) IsNodeDown(id string) bool {
	return f.detector != nil && f.detector.IsNodeDown(id)
}

// UploadTargets returns the addresses of the nodes a file uploaded in the dashboard
// may be stored on, best first, with "" for this one: its holders, those last that
// are known to be down.
func (f *FailoverProxy) UploadTargets(bucket, key string) []string {
	var up, down []string
	addrs := f.NodeAddrs()
	holders := f.ring.GetNodes(bucket, key, f.dataReplicas(bucket))
	for _, id := range holders {
		switch addr := addrs[id]; {
		case id == f.node.NodeID():
			up = append(up, "")
		case addr == "":
		case f.detector != nil && f.detector.IsNodeDown(id):
			down = append(down, addr)
		default:
			up = append(up, addr)
		}
	}
	if len(up)+len(down) == 0 {
		return []string{""} // no other node is known yet
	}
	return append(up, down...)
}

// SetReplicaPolicy wires a per-bucket replica count, so a bucket holding data
// that is cheap to recreate can be stored once while the rest keeps its copies
// (issue #39). Unset means every bucket uses the cluster default.
func (f *FailoverProxy) SetReplicaPolicy(fn func(bucket string) int) { f.replicasFor = fn }

// dataReplicas is the number of ring nodes that hold this bucket's data — the set
// a read may legitimately be served from. Never less than 1.
//
// Lowering a bucket's replica count leaves earlier objects with copies on nodes
// that are no longer holders. Reads stay correct because the ring order is stable,
// so the primary holder is unchanged and still has the data; the surplus copies
// are simply dead weight until the object is deleted (a delete reaps every node)
// or a rebalance runs.
func (f *FailoverProxy) dataReplicas(bucket string) int {
	n := f.placement.ReplicaCount
	if f.replicasFor != nil {
		if perBucket := f.replicasFor(bucket); perBucket > 0 {
			n = perBucket
		}
	}
	if n < 1 {
		n = 1
	}
	return n
}

// ForwardWithRetry forwards a request to the node that should serve it, moving on
// to the next holder when a hop fails before the client has seen anything.
//
// The retry is what keeps a momentary blip off the client: a pooled connection the
// peer just closed, a peer whose accept queue is briefly full, a pod restarting.
// Each of those used to surface as a 502 Bad Gateway that succeeded the moment the
// caller tried again (issue #42) — so the caller's retry is one we can do here,
// before the error ever leaves the cluster.
func (f *FailoverProxy) ForwardWithRetry(w http.ResponseWriter, r *http.Request, bucket, key string) bool {
	target := f.ShouldProxy(bucket, key)
	if target == "" {
		return false // handle locally
	}

	// A hop that fails before answering may still have read part of the request
	// body. Sending what is left of it to the next holder would store a truncated
	// object, and with a chunked upload, which declares no length, that holder
	// cannot tell and answers 200. Once any byte of the body has gone, the only
	// safe answer is to fail the request so the client sends it again whole.
	var body *countingBody
	if r.Body != nil && r.Body != http.NoBody {
		body = &countingBody{ReadCloser: r.Body}
		r.Body = body
	}
	for _, node := range f.forwardCandidates(bucket, key, target) {
		served, err := f.forwardHop(w, r, node)
		if served {
			return true
		}
		if body != nil && body.read.Load() > 0 {
			slog.Error("proxy: hop failed after reading part of the request body, not retrying on another holder",
				"bucket", bucket, "key", key, "node", node, "body_bytes_sent", body.read.Load())
			WriteUnavailable(w)
			return true
		}
		// A bodiless write the holder may already have applied must not be
		// applied a second time by the next holder. err is nil when the node is
		// unknown, which means nothing was sent.
		if err != nil && !safeToReplay(r, err, false) {
			slog.Error("proxy: hop failed after the request may have reached the holder, not retrying on another holder",
				"bucket", bucket, "key", key, "node", node, "method", r.Method, "error", err)
			WriteUnavailable(w)
			return true
		}
	}

	slog.Error("proxy: every candidate node failed", "bucket", bucket, "key", key, "primary", target)
	WriteUnavailable(w)
	return true
}

// forwardCandidates lists the nodes a request may be tried against, target first
// and then the object's other data holders. Only holders are included: a node
// outside the holder set has no copy of the object and would answer a read with a
// phantom 404 (issue #37).
func (f *FailoverProxy) forwardCandidates(bucket, key, target string) []string {
	candidates := []string{target}
	selfID := f.node.NodeID()
	for _, id := range f.ring.GetNodes(bucket, key, f.dataReplicas(bucket)) {
		if id != target && id != selfID {
			candidates = append(candidates, id)
		}
	}
	return candidates
}

// ForwardToDataHolder re-routes a read that this node cannot satisfy to a peer
// that holds the object's data, and reports whether one served it.
//
// It closes the window opened by asynchronous replica placement. Object metadata
// travels through Raft and lands on every node at once, but the object's BYTES are
// pushed to the other holders in the background after the write completes. Until
// that push lands, a holder can be in a state where its metadata says the object
// exists while its disk does not have it — and because any holder may serve a read
// locally, a GET arriving there returned "not found" for an object that had just
// been written successfully (issue #42, and the same desync behind the rclone
// reports in issue #40). The bigger the object the wider the window: 4 MiB objects
// missed on 43% of reads in a 3-node cluster under load.
//
// Metadata still decides whether the object exists. This only answers the separate
// question of WHICH node has the bytes, so a delete stays a delete (issue #34).
//
// Returns whether a peer served the read, and whether any holder was unreachable.
// The caller needs both: an object whose holder is merely restarting is
// temporarily unavailable rather than absent, and calling it "not found" is a
// wrong answer the client cannot recover from.
func (f *FailoverProxy) ForwardToDataHolder(w http.ResponseWriter, r *http.Request, bucket, key string) (served, unreachable bool) {
	if r.Header.Get(dataFallbackHeader) != "" {
		return false, false // already a fallback hop: never bounce it around the ring
	}
	selfID := f.node.NodeID()
	// Marked on a copy: the caller still has to tell a client's request from one
	// another node sent.
	r = r.Clone(r.Context())
	r.Header.Set(dataFallbackHeader, selfID)

	peers := make([]string, 0, f.dataReplicas(bucket))
	for _, id := range f.ring.GetNodes(bucket, key, f.dataReplicas(bucket)) {
		if id != selfID {
			peers = append(peers, id)
		}
	}

	for _, id := range peers {
		// A peer whose own copy has not landed yet answers 404 too. It is held
		// back, also from the last one: whether the object is missing or only on
		// its way is for the node that has its record to say.
		pw := &peekWriter{ResponseWriter: w, discardNotFound: true}
		if !f.forwardOnce(pw, r, id) {
			unreachable = true
			continue
		}
		if !pw.discarded {
			slog.Debug("proxy: served read from peer holder after local data miss",
				"bucket", bucket, "key", key, "peer", id)
			return true, false
		}
		// It did not say the data is missing, only that it cannot serve it now.
		if pw.discardedStatus == http.StatusServiceUnavailable {
			unreachable = true
		}
	}
	// A node that has just joined does not know all the others yet, and has not
	// asked them.
	if servers, err := f.node.Servers(); err == nil && f.ring.NodeCount() < len(servers) {
		unreachable = true
	}
	return false, unreachable
}

// peekWriter withholds a proxied response until its status is known, so a 404 from
// a peer that is also still waiting for its replica copy can be dropped and the
// next holder tried. Anything it does commit to streams straight through, so a
// large object is never buffered.
type peekWriter struct {
	http.ResponseWriter
	discardNotFound bool
	hdr             http.Header
	committed       bool
	discarded       bool
	discardedStatus int
}

func (p *peekWriter) Header() http.Header {
	if p.hdr == nil {
		p.hdr = make(http.Header)
	}
	return p.hdr
}

func (p *peekWriter) WriteHeader(code int) {
	if p.committed || p.discarded {
		return
	}
	// An informational answer from the other node (100 Continue, 103 Early
	// Hints) is not the status. It used to be taken for it, so the real one,
	// a 404 to fall through on or an error, was dropped. The client's own
	// Expect: 100-continue is answered by this server, so it is not passed on.
	if code >= 100 && code < 200 {
		return
	}
	// A peer whose own copy is behind answers 503 (it cannot hop on), and
	// another holder may have the current bytes: try it too.
	if (code == http.StatusNotFound || code == http.StatusServiceUnavailable) && p.discardNotFound {
		p.discarded = true
		p.discardedStatus = code
		return
	}
	p.committed = true
	dst := p.ResponseWriter.Header()
	for k, v := range p.hdr {
		dst[k] = v
	}
	p.ResponseWriter.WriteHeader(code)
}

func (p *peekWriter) Write(b []byte) (int, error) {
	if p.discarded {
		return len(b), nil // swallow the rejected 404 body
	}
	if !p.committed {
		p.WriteHeader(http.StatusOK)
		if p.discarded {
			return len(b), nil
		}
	}
	return p.ResponseWriter.Write(b)
}

func (p *peekWriter) Flush() {
	if p.discarded || !p.committed {
		return
	}
	if f, ok := p.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// dataFallbackHeader marks a hop taken because the previous node had the object's
// metadata but not its data, so the receiving node knows not to bounce it on.
const dataFallbackHeader = "X-VaultS3-Data-Fallback"

// OnNodeDown is called when the detector declares a node as down.
// It updates the hash ring and proxy state.
func (f *FailoverProxy) OnNodeDown(nodeID string) {
	slog.Warn("failover: node down, traffic will route to replicas",
		"node_id", nodeID,
	)
	// Don't remove from ring — the ring is used to determine ownership.
	// The failover logic in ShouldProxy skips down nodes.
	// This preserves object placement for when the node recovers.
}

// OnNodeRecover is called when a previously down node comes back.
func (f *FailoverProxy) OnNodeRecover(nodeID string) {
	slog.Info("failover: node recovered, resuming normal routing",
		"node_id", nodeID,
	)
}
