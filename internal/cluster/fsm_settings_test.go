package cluster

import (
	"sync/atomic"
	"testing"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// An applied write or delete under /system/settings/ calls the registered
// notifier; any other key does not. The notifier is how every node learns of
// a change another node made.
func TestFSMApplySettingsKeyNotifies(t *testing.T) {
	tests := []struct {
		name string
		op   bongov1.Op
		key  string
		want int32
	}{
		{"area put", bongov1.Op_OP_PUT, "/system/settings/clamav", 1},
		{"area delete", bongov1.Op_OP_DELETE, "/system/settings/clamav", 1},
		{"unrelated system key", bongov1.Op_OP_PUT, "/system/config/test", 0},
		{"user key", bongov1.Op_OP_PUT, "/user/u1/preferences", 0},
		{"lookalike prefix", bongov1.Op_OP_PUT, "/system/settingsx/clamav", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newFSMTestEnv(t)
			var calls atomic.Int32
			env.fsm.SetSettingsNotifier(func() { calls.Add(1) })
			cmd := &bongov1.RaftCommand{Op: tc.op, Key: []byte(tc.key), Value: []byte("v")}
			if res := env.fsm.Apply(makeProtoLog(1, cmd)); res != nil {
				t.Fatalf("Apply: %v", res)
			}
			if got := calls.Load(); got != tc.want {
				t.Errorf("notifier called %d times, want %d", got, tc.want)
			}
		})
	}
}

// With no notifier registered (an agent that has not started its settings
// worker) an apply under the prefix is harmless.
func TestFSMApplySettingsKeyWithoutNotifier(t *testing.T) {
	env := newFSMTestEnv(t)
	cmd := &bongov1.RaftCommand{Op: bongov1.Op_OP_PUT, Key: []byte("/system/settings/rspamd"), Value: []byte("v")}
	if res := env.fsm.Apply(makeProtoLog(1, cmd)); res != nil {
		t.Fatalf("Apply: %v", res)
	}
}
