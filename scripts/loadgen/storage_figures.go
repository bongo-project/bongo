package main

import "math"

// This file is the arithmetic of the storage report, kept free of I/O so the
// tests can pin it. A figure that cannot be computed (a division by zero, a
// missing input) is nil, never NaN or Inf, and prints as "n/a".

// unitCost is a cost spread over one unit (an account or a message).
type unitCost struct {
	Allocated float64 `json:"allocated_bytes"`
	Apparent  float64 `json:"apparent_bytes"`
	Files     float64 `json:"files"`
	Inodes    float64 `json:"inodes"`
}

func subMeasure(a, b measure) measure {
	return measure{
		Files: a.Files - b.Files, Dirs: a.Dirs - b.Dirs,
		Apparent: a.Apparent - b.Apparent, Allocated: a.Allocated - b.Allocated,
	}
}

// perUnit divides a measure by n. It returns nil for n of zero or less.
func perUnit(m measure, n float64) *unitCost {
	if n <= 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return nil
	}
	return &unitCost{
		Allocated: float64(m.Allocated) / n, Apparent: float64(m.Apparent) / n,
		Files: float64(m.Files) / n, Inodes: float64(m.Inodes()) / n,
	}
}

// accountCost is the fixed cost of one account with no mail: the empty shape
// less the baseline of a node with no accounts, shared by the users. One
// account alone would be lost in the noise (Pebble tables are shared), so the
// shape holds many and this divides.
func accountCost(empty, baseline measure, users int) *unitCost {
	return perUnit(subMeasure(empty, baseline), float64(users))
}

// messageCost is the marginal cost of one message in a shape: what is left
// after the baseline and the fixed cost of every account, per message. It is
// nil when there are no messages or no account cost to subtract.
func messageCost(shape, baseline measure, users int, acct *unitCost, messages int64) *unitCost {
	if acct == nil {
		return nil
	}
	left := subMeasure(shape, baseline)
	n := float64(users)
	left.Allocated -= int64(math.Round(n * acct.Allocated))
	left.Apparent -= int64(math.Round(n * acct.Apparent))
	left.Files -= int64(math.Round(n * acct.Files))
	// Inodes is files plus dirs; carry the directory part through Dirs.
	left.Dirs -= int64(math.Round(n * (acct.Inodes - acct.Files)))
	return perUnit(left, float64(messages))
}

// ratio returns a over b, or nil when b is not positive.
func ratio(a, b int64) *float64 {
	if b <= 0 {
		return nil
	}
	v := float64(a) / float64(b)
	return &v
}

// roundUp rounds n up to a whole number of blocks: a one-byte file takes a
// whole block. A block size of zero or less leaves n unchanged.
func roundUp(n, block int64) int64 {
	if block <= 0 || n <= 0 {
		return max(n, 0)
	}
	return (n + block - 1) / block * block
}

// savingPercent is how much smaller after is than before, in percent. It is
// nil when before is not positive and negative when the data grew.
func savingPercent(before, after int64) *float64 {
	if before <= 0 {
		return nil
	}
	v := 100 * float64(before-after) / float64(before)
	return &v
}

// mbPerSecond is bytes over seconds in MiB/s, nil without a positive time.
func mbPerSecond(bytes int64, seconds float64) *float64 {
	if seconds <= 0 || bytes < 0 {
		return nil
	}
	v := float64(bytes) / (1 << 20) / seconds
	return &v
}

// perItem is a over n, nil for n of zero or less.
func perItem(a int64, n int64) *float64 {
	if n <= 0 {
		return nil
	}
	v := float64(a) / float64(n)
	return &v
}

// ext4DefaultInodeRatio is mke2fs's default bytes-per-inode: one inode for
// every 16,384 bytes of capacity (inode_ratio in /etc/mke2fs.conf, which a
// distribution can change: check the conf on the host that is sized). A
// workload that allocates fewer bytes per inode than this runs out of inodes
// before it runs out of space.
const ext4DefaultInodeRatio = 16384

// inodeVerdict reports the allocated bytes per inode of a set of files and
// whether a default ext4 would run out of inodes before bytes under that mix.
// Both are nil when either figure is zero.
func inodeVerdict(allocated, inodes int64) (perInode *float64, inodesFirst *bool) {
	if allocated <= 0 || inodes <= 0 {
		return nil, nil
	}
	v := float64(allocated) / float64(inodes)
	first := v < ext4DefaultInodeRatio
	return &v, &first
}

// shapeFigures are the derived numbers of one loaded shape.
type shapeFigures struct {
	// DiskTotal is the closed walk less the baseline node, in allocated bytes.
	DiskTotal int64 `json:"disk_total_allocated_bytes"`
	// DiskPerMessage is DiskTotal over messages, everything included.
	DiskPerMessage *float64 `json:"disk_per_message_bytes"`
	// DiskPerAccount is DiskTotal over accounts.
	DiskPerAccount *float64 `json:"disk_per_account_bytes"`
	// RatioToRaw is DiskTotal over the raw size of the mail loaded.
	RatioToRaw *float64 `json:"disk_to_raw_ratio"`
	// FilesPerMessage and InodesPerMessage count the whole node less baseline.
	FilesPerMessage  *float64 `json:"files_per_message"`
	InodesPerMessage *float64 `json:"inodes_per_message"`
	FilesPerAccount  *float64 `json:"files_per_account"`
	InodesPerAccount *float64 `json:"inodes_per_account"`
	// BytesPerInode is the whole node's allocated bytes over its inodes (files
	// plus directories), less the baseline node. InodesRunOutFirst is true when
	// that is below ext4's default inode ratio, so a default ext4 of this
	// shape would be out of inodes with space left.
	BytesPerInode     *float64 `json:"allocated_bytes_per_inode"`
	InodesRunOutFirst *bool    `json:"inodes_run_out_before_bytes_on_default_ext4"`
	// Marginal is the per-message cost with the fixed cost of the accounts
	// taken out; MarginalByClass is the same per class.
	Marginal        *unitCost            `json:"marginal_per_message"`
	MarginalByClass map[string]*unitCost `json:"marginal_per_message_by_class,omitempty"`
}

// deriveFigures computes a shape's figures. baseline is the node with no
// accounts, acct the fixed cost of one account (total and per class).
func deriveFigures(shape, baseline *walkResult, users int, messages, rawBytes int64,
	acct *unitCost, acctByClass map[string]*unitCost) shapeFigures {
	var f shapeFigures
	net := subMeasure(shape.Total, baseline.Total)
	f.DiskTotal = net.Allocated
	f.DiskPerMessage = perItem(net.Allocated, messages)
	f.DiskPerAccount = perItem(net.Allocated, int64(users))
	f.RatioToRaw = ratio(net.Allocated, rawBytes)
	f.FilesPerMessage = perItem(net.Files, messages)
	f.InodesPerMessage = perItem(net.Inodes(), messages)
	f.FilesPerAccount = perItem(net.Files, int64(users))
	f.InodesPerAccount = perItem(net.Inodes(), int64(users))
	f.BytesPerInode, f.InodesRunOutFirst = inodeVerdict(net.Allocated, net.Inodes())
	f.Marginal = messageCost(shape.Total, baseline.Total, users, acct, messages)
	f.MarginalByClass = map[string]*unitCost{}
	for _, cls := range storageClasses {
		f.MarginalByClass[cls] = messageCost(shape.class(cls), baseline.class(cls), users, acctByClass[cls], messages)
	}
	return f
}

// accountCosts is accountCost for the total and for every class.
func accountCosts(empty, baseline *walkResult, users int) (*unitCost, map[string]*unitCost) {
	by := map[string]*unitCost{}
	for _, cls := range storageClasses {
		by[cls] = accountCost(empty.class(cls), baseline.class(cls), users)
	}
	return accountCost(empty.Total, baseline.Total, users), by
}
