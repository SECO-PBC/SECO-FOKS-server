// Copyright (c) 2025 ne43, Inc.
// Licensed under the MIT License. See LICENSE in the project root for details.

package core

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Stage timers: what an RpcStats scope's local time was spent on.
//
// A scope splits an operation's wall time into time with an RPC in flight and
// the rest, "local". On a phone at cold start the local part is most of it --
// a membership-chain dump that takes 0.2 s warm took 6 s cold while making a
// handful of round trips -- and local time alone cannot say whether that was
// waiting for a lock another operation held, loading the user's own chain,
// re-probing the server or queueing for the database. Each stage below times
// one of those, in the scope it ran under and every enclosing one.
//
// Measurement only: a stage changes nothing about what it times. Outside a
// scope a timer costs one context lookup.

// OpStage names one timed wait or step. A closed set, so a typo is a compile
// error and a reader of a scope's numbers can find each one's site here.
type OpStage string

const (
	// Waiting for TeamMinder.exploreMu: an exploration or another load of the
	// user's membership chain held it.
	StageExploreLockWait OpStage = "exploreLockWait"
	// LoadMe: loading the user's own sigchain (round trips included).
	StageLoadMe OpStage = "loadMe"
	// Waiting for another step of the same operation to finish its LoadMe,
	// to share it (load-me scope).
	StageLoadMeShareWait OpStage = "loadMeShareWait"
	// Waiting for the UserContext lock to get the user's RPC client. The
	// first caller makes the client, fetching its certificate from the
	// server, under that lock.
	StageUserLockWait OpStage = "userLockWait"
	// Making the user's RPC client under the UserContext lock: its
	// certificate (which may be fetched from the server). Not the dial,
	// which the first call makes (StageConnect).
	StageUserClientMake OpStage = "userClientMake"
	// Getting a connection for an RPC (RpcClient.Connect, before the call is
	// counted): the dial and TLS handshake on a client's first call, or the
	// wait for another caller's dial. Near zero once connected.
	StageConnect OpStage = "connect"
	// Waiting for Probe.refreshMu, held by a re-probe of the server.
	StageProbeRefreshWait OpStage = "probeRefreshWait"
	// Re-probing the server after a failed probe, under Probe.refreshMu.
	StageProbeRun OpStage = "probeRun"
	// Waiting for a local database's mutex, which serializes all its access.
	StageDBWait OpStage = "dbWait"
	// Holding a local database's mutex: the query or transaction itself.
	StageDBHeld OpStage = "dbHeld"
	// Backing off before retrying a chain load that lost a merkle race.
	StageChainRetryWait OpStage = "chainRetryWait"
	// Loading the user's own team-membership chain (refreshUserTML,
	// loadUserTMLLocked), its LoadMe included. Not the per-team membership
	// loads an exploration makes.
	StageMembershipChainLoad OpStage = "membershipChainLoad"
)

// OpStageStat is one stage's total within a scope: how many times it ran and
// for how long altogether. Stages that ran concurrently (inside a fan-out) are
// summed, so a total can exceed the scope's wall time.
type OpStageStat struct {
	Stage OpStage
	Count int
	Dur   time.Duration
}

// AddStage records one run of stage, of length d, in this scope and every
// enclosing one. A nil receiver drops it.
func (s *RpcStats) AddStage(stage OpStage, d time.Duration) {
	for ; s != nil; s = s.parent {
		s.addStageSelf(stage, d)
	}
}

func (s *RpcStats) addStageSelf(stage OpStage, d time.Duration) {
	s.Lock()
	defer s.Unlock()
	if s.stages == nil {
		s.stages = make(map[OpStage]*OpStageStat)
	}
	st := s.stages[stage]
	if st == nil {
		st = &OpStageStat{Stage: stage}
		s.stages[stage] = st
	}
	st.Count++
	st.Dur += d
}

// Stages returns the scope's stage totals, longest first.
func (s *RpcStats) Stages() []OpStageStat {
	if s == nil {
		return nil
	}
	s.Lock()
	defer s.Unlock()
	ret := make([]OpStageStat, 0, len(s.stages))
	for _, v := range s.stages {
		ret = append(ret, *v)
	}
	sort.Slice(ret, func(i, j int) bool {
		if ret[i].Dur != ret[j].Dur {
			return ret[i].Dur > ret[j].Dur
		}
		return ret[i].Stage < ret[j].Stage
	})
	return ret
}

// TimeStage starts timing stage for the operation whose scope ctx carries;
// call the returned func when the stage ends. Outside a scope it times
// nothing.
func TimeStage(ctx context.Context, stage OpStage) func() {
	st := RpcStatsFromContext(ctx)
	if st == nil {
		return func() {}
	}
	start := time.Now()
	return func() { st.AddStage(stage, time.Since(start)) }
}

// stagesLogArg renders the stage totals as one log field.
func stagesLogArg(stages []OpStageStat) string {
	parts := make([]string, 0, len(stages))
	for _, v := range stages {
		parts = append(parts, fmt.Sprintf("%s=%dx%dms", v.Stage, v.Count, v.Dur.Milliseconds()))
	}
	return strings.Join(parts, " ")
}
