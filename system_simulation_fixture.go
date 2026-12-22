package main

import (
	spec "github.com/apteva/app-sdk/agentsystem"
	"time"
)

// Evidence is a one-shot input, never a caller-provided simulation report.
// Only the worker reads the evidence and writes the report.
func (s *Server) acceptFixtureEvidence(pid string, uid int64, id string, in spec.FixtureEvidence) (spec.SimulationRun, error) {
	var empty spec.SimulationRun
	v, ok := s.simulations.Load(id)
	if !ok {
		return empty, conflictRoute()
	}
	r := v.(*simulationRun)
	if r.pid != pid || uid != r.uid || r.mode != "fixture" || s.effectiveRoleOnProject(uid, pid) != ProjectOwner {
		return empty, deniedRoute()
	}
	n, statuses := 0, 0
	for _, a := range r.c.Expect {
		if p := a.Probe; p != nil {
			n++
			if p.Status != 0 {
				statuses++
				code, ok := in.Status[p.ID]
				if !ok || code != 0 && (code < 100 || code > 599) {
					return empty, invalidRoute("invalid HTTP observation")
				}
			}
			if _, ok := in.Probes[p.ID]; !ok {
				return empty, invalidRoute("missing fixture evidence")
			}
		}
	}
	if len(in.Status) != statuses || in.ElapsedMS < 0 || len(in.Probes) != n || in.Turns < 0 || in.Tokens < 0 || in.CostUSD < 0 {
		return empty, invalidRoute("invalid fixture evidence")
	}
	x, err := s.store.simulation(pid, id)
	if err != nil {
		return empty, err
	}
	if x.Status != "running" || r.ctx.Err() != nil || !r.submitted.CompareAndSwap(false, true) {
		return empty, conflictRoute()
	}
	r.evidence <- in
	return x, nil
}

func (r *simulationRun) fixtureTime() time.Time {
	speed := r.c.Input.Speed
	if speed <= 1 {
		return time.Now().UTC()
	}
	return r.start.Add(time.Duration(float64(time.Since(r.start)) * speed))
}

func (r *simulationRun) awaitFixture() error {
	r.persist()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return r.ctx.Err()
		case r.proof = <-r.evidence:
			_, err := r.env.clock.Advance(r.fixtureTime())
			return err
		case <-tick.C:
			if _, err := r.env.clock.Advance(r.fixtureTime()); err != nil {
				return err
			}
			if err := r.collect(); err != nil {
				return err
			}
			if err := r.budget(); err != nil {
				return err
			}
			r.persist()
		}
	}
}
