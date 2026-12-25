package repo

import (
	"context"
	"errors"
	"fmt"

	kopia "github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/kopia/kopia/snapshot/snapshotmaintenance"
)

// Retention is how many snapshots of each source to keep. A snapshot is kept if
// any rule keeps it: Last keeps the newest ones, and each other rule keeps the
// newest snapshot of that many recent hours, days and so on.
type Retention struct {
	Last    int `json:"last"`
	Hourly  int `json:"hourly"`
	Daily   int `json:"daily"`
	Weekly  int `json:"weekly"`
	Monthly int `json:"monthly"`
	Yearly  int `json:"yearly"`
}

// DefaultRetention is used by new repositories.
var DefaultRetention = Retention{Last: 10, Hourly: 48, Daily: 7, Weekly: 4, Monthly: 24, Yearly: 3}

func (p Retention) validate() error {
	total := 0

	for _, n := range []int{p.Last, p.Hourly, p.Daily, p.Weekly, p.Monthly, p.Yearly} {
		if n < 0 {
			return errors.New("retention numbers cannot be negative")
		}

		total += n
	}

	if total == 0 {
		return errors.New("retention must keep at least one snapshot")
	}

	return nil
}

// setDefaults configures a new repository.
func (r *Repo) setDefaults(ctx context.Context) error {
	return kopia.WriteSession(ctx, r.rep, kopia.WriteSessionOptions{Purpose: "setup"}, func(ctx context.Context, w kopia.RepositoryWriter) error {
		pol := &policy.Policy{
			CompressionPolicy: policy.CompressionPolicy{CompressorName: "zstd"},
			RetentionPolicy:   DefaultRetention.kopia(),
		}
		if err := policy.SetPolicy(ctx, w, policy.GlobalPolicySourceInfo, pol); err != nil {
			return err
		}

		p := maintenance.DefaultParams()
		p.Owner = r.rep.ClientOptions().UsernameAtHost()

		return maintenance.SetParams(ctx, w, &p)
	})
}

// kopia sets every rule explicitly: an unset one would get Kopia's default.
func (p Retention) kopia() policy.RetentionPolicy {
	opt := func(n int) *policy.OptionalInt { v := policy.OptionalInt(n); return &v }

	return policy.RetentionPolicy{
		KeepLatest: opt(p.Last), KeepHourly: opt(p.Hourly), KeepDaily: opt(p.Daily),
		KeepWeekly: opt(p.Weekly), KeepMonthly: opt(p.Monthly), KeepAnnual: opt(p.Yearly),
	}
}

// Retention returns the repository's retention rules.
func (r *Repo) Retention(ctx context.Context) (Retention, error) {
	pol, _, _, err := policy.GetEffectivePolicy(ctx, r.rep, policy.GlobalPolicySourceInfo)
	if err != nil {
		return Retention{}, err
	}

	k := pol.RetentionPolicy

	return Retention{
		Last: k.KeepLatest.OrDefault(0), Hourly: k.KeepHourly.OrDefault(0), Daily: k.KeepDaily.OrDefault(0),
		Weekly: k.KeepWeekly.OrDefault(0), Monthly: k.KeepMonthly.OrDefault(0), Yearly: k.KeepAnnual.OrDefault(0),
	}, nil
}

// SetRetention changes the rules for every source in the repository. Nothing is
// deleted until Prune runs.
func (r *Repo) SetRetention(ctx context.Context, p Retention) error {
	if err := p.validate(); err != nil {
		return err
	}

	pol, err := policy.GetDefinedPolicy(ctx, r.rep, policy.GlobalPolicySourceInfo)
	if errors.Is(err, policy.ErrPolicyNotFound) {
		pol, err = &policy.Policy{}, nil
	}

	if err != nil {
		return err
	}

	pol.RetentionPolicy = p.kopia()

	return kopia.WriteSession(ctx, r.rep, kopia.WriteSessionOptions{Purpose: "retention"}, func(ctx context.Context, w kopia.RepositoryWriter) error {
		return policy.SetPolicy(ctx, w, policy.GlobalPolicySourceInfo, pol)
	})
}

// PruneResult is what Prune did, or with dryRun would do.
type PruneResult struct {
	Expired []Snapshot
	// CleanupOwner is set when another computer is responsible for freeing
	// space in this repository, so this one only removed its own snapshots.
	CleanupOwner string
}

// Prune removes this computer's snapshots that no retention rule keeps, then
// frees unused space. Space is released only once data has been unused for
// about a day, which is what makes it safe while other computers back up.
func (r *Repo) Prune(ctx context.Context, dryRun bool) (PruneResult, error) {
	return r.prune(ctx, dryRun, maintenance.SafetyFull)
}

func (r *Repo) prune(ctx context.Context, dryRun bool, safety maintenance.SafetyParameters) (PruneResult, error) {
	var res PruneResult

	direct, ok := r.rep.(kopia.DirectRepository)
	if !ok {
		return res, errors.New("repository does not support pruning")
	}

	all, err := r.manifests(ctx)
	if err != nil {
		return res, err
	}

	byID := map[manifest.ID]*snapshot.Manifest{}
	for _, m := range all {
		byID[m.ID] = m
	}

	sources, err := snapshot.ListSources(ctx, r.rep)
	if err != nil {
		return res, err
	}

	me := r.rep.ClientOptions()

	err = kopia.WriteSession(ctx, r.rep, kopia.WriteSessionOptions{Purpose: "retention"}, func(ctx context.Context, w kopia.RepositoryWriter) error {
		for _, src := range sources {
			if src.Host != me.Hostname || src.UserName != me.Username {
				continue
			}

			ids, err := policy.ApplyRetentionPolicy(ctx, w, src, !dryRun)
			if err != nil {
				return err
			}

			for _, id := range ids {
				if m := byID[id]; m != nil { // others are checkpoints
					res.Expired = append(res.Expired, toSnapshot(m))
				}
			}
		}

		return nil
	})
	if err != nil {
		return res, fmt.Errorf("apply retention: %w", err)
	}

	if dryRun {
		return res, nil
	}

	err = kopia.DirectWriteSession(ctx, direct, kopia.WriteSessionOptions{Purpose: "cleanup"}, func(ctx context.Context, w kopia.DirectRepositoryWriter) error {
		return snapshotmaintenance.Run(ctx, w, maintenance.ModeFull, false, safety)
	})

	var notOwned maintenance.NotOwnedError
	if errors.As(err, &notOwned) {
		res.CleanupOwner = notOwned.Owner
		return res, nil
	}

	if err != nil {
		return res, fmt.Errorf("free space: %w", err)
	}

	return res, nil
}

// VerifyResult is the outcome of Verify.
type VerifyResult struct {
	Snapshots int
	Objects   int64
	BytesRead int64
	Errors    []string
}

// Verify checks that everything the snapshots need exists on the server. With
// readData it also downloads and decrypts all of it, which detects damage but
// is as slow as a full restore; open the repository with OpenUncached for that.
func (r *Repo) Verify(ctx context.Context, readData bool) (VerifyResult, error) {
	direct, ok := r.rep.(kopia.DirectRepository)
	if !ok {
		return VerifyResult{}, errors.New("repository does not support verification")
	}

	mans, err := r.manifests(ctx)
	if err != nil {
		return VerifyResult{}, err
	}

	blobs, err := blob.ReadBlobMap(ctx, direct.BlobReader())
	if err != nil {
		return VerifyResult{}, fmt.Errorf("list stored data: %w", err)
	}

	opts := snapshotfs.VerifierOptions{BlobMap: blobs, MaxErrors: 1000}
	if readData {
		opts.VerifyFilesPercent = 100
	}

	got, err := snapshotfs.NewVerifier(ctx, r.rep, opts).InParallel(ctx, func(tw *snapshotfs.TreeWalker) error {
		for _, m := range mans {
			root, err := snapshotfs.SnapshotRoot(r.rep, m)
			if err != nil {
				return err
			}

			// Failures are collected in the result.
			tw.Process(ctx, root, m.Source.Path+"@"+string(m.ID)) //nolint:errcheck
		}

		return nil
	})

	res := VerifyResult{
		Snapshots: len(mans),
		Objects:   got.Stats.ProcessedObjectCount,
		BytesRead: got.Stats.ReadBytes,
		Errors:    got.ErrorStrings,
	}

	if ctx.Err() != nil {
		return res, ctx.Err()
	}

	if err != nil && len(res.Errors) == 0 {
		return res, err
	}

	return res, nil
}
