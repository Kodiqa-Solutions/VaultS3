package server

import (
	"path/filepath"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/api"
	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
)

type fakeEventHooks struct{ notify, lambda api.ReplicationFunc }

func (f *fakeEventHooks) SetNotificationFunc(fn api.ReplicationFunc) { f.notify = fn }
func (f *fakeEventHooks) SetLambdaFunc(fn api.ReplicationFunc)       { f.lambda = fn }

// Dashboard uploads and rollbacks got no event notifications and ran no
// lambda triggers, because the dashboard API was never handed the functions
// the S3 handler uses. The notification function is always handed over (it
// also feeds the live event stream), the lambda one when lambda is on.
func TestDashboardGetsTheS3EventHooks(t *testing.T) {
	for _, lambdaOn := range []bool{false, true} {
		dir := t.TempDir()
		cfg := &config.Config{}
		cfg.Server.Address = "127.0.0.1"
		cfg.Storage.DataDir = filepath.Join(dir, "data")
		cfg.Storage.MetadataDir = filepath.Join(dir, "metadata")
		cfg.Auth.AdminAccessKey = "vaults3-admin"
		cfg.Auth.AdminSecretKey = "vaults3-secret-change-me"
		cfg.Memory.MaxSearchEntries = 100
		cfg.Lambda.Enabled = lambdaOn
		cfg.Lambda.MaxWorkers = 1
		cfg.Lambda.QueueSize = 1
		srv, err := New(cfg)
		if err != nil {
			t.Fatalf("create server: %v", err)
		}
		var hooks fakeEventHooks
		srv.wireDashboardEvents(&hooks)
		if hooks.notify == nil {
			t.Errorf("lambda=%v: the dashboard got no notification function", lambdaOn)
		}
		if (hooks.lambda != nil) != lambdaOn {
			t.Errorf("lambda=%v: dashboard lambda function set = %v", lambdaOn, hooks.lambda != nil)
		}
		// The function handed over is the one that feeds the event stream and
		// the dispatcher; calling it must not panic on a bucket with no config.
		if hooks.notify != nil {
			hooks.notify("s3:ObjectCreated:Put", "b", "k", 1, "e", "")
		}
		srv.Close()
	}
}
