package storage

// Placement tells a cluster about object data written on this node outside the S3
// handler. Without it the data was on this node only until the replica repair ran.
// The zero value does nothing, as on a single server.
type Placement struct {
	// Written notes which object a local data file holds now. It is called while
	// the key's lock is held, or a copy would not be sent.
	Written func(bucket, key, versionID, etag string)
	// Copy sends an object that is stored and recorded to the other nodes that are
	// to hold it. It can wait for a free slot, so it is called without locks.
	Copy func(bucket, key, versionID, etag string, size int64)
}

func (p Placement) NoteWritten(bucket, key, versionID, etag string) {
	if p.Written != nil {
		p.Written(bucket, key, versionID, etag)
	}
}

func (p Placement) SendCopies(bucket, key, versionID, etag string, size int64) {
	if p.Copy != nil {
		p.Copy(bucket, key, versionID, etag, size)
	}
}
