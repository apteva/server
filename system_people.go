package main

import (
	"maps"
	"slices"
	"strings"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// People of a system are roles, such as the operator of a line. The bindings
// say which account has the role here. The owner can always answer for them, so
// a question never waits for somebody who does not exist.

// planPeople warns about people whom nobody here stands for.
func (s *Server) planPeople(pid string, p *systemPlan, target spec.System) {
	for _, k := range slices.Sorted(maps.Keys(target.People)) {
		var email string
		if target.Bindings != nil {
			email = target.Bindings.People[k].Email
		}
		if email == "" {
			p.Warnings = append(p.Warnings, "people."+k+": nobody has this role yet, so the owner answers. Set bindings.people."+k)
		} else if u, err := s.store.GetUserByEmail(strings.ToLower(email)); err != nil || u == nil || s.effectiveRoleOnProject(u.ID, pid) == "" {
			p.Warnings = append(p.Warnings, "people."+k+": "+email+" is no member of this project, so the owner answers until then")
		}
	}
}

// addresses are the people for whom an account can speak. An owner speaks for
// everybody.
func (s *Server) addresses(pid string, doc spec.System, uid int64) []string {
	role := s.effectiveRoleOnProject(uid, pid)
	if uid <= 0 || role == "" {
		return nil
	}
	var out []string
	if role == ProjectOwner {
		out = append(out, spec.Owner)
	}
	u, err := s.store.GetUserByID(uid)
	if err != nil {
		u = nil
	}
	for _, k := range slices.Sorted(maps.Keys(doc.People)) {
		own := u != nil && doc.Bindings != nil && doc.Bindings.People[k].Email != "" && strings.EqualFold(doc.Bindings.People[k].Email, u.Email)
		if role == ProjectOwner || own {
			out = append(out, "@"+k)
		}
	}
	return out
}

// ownAddresses is what limits a member who only watches the project to their own
// questions. Nil means no limit.
func (s *Server) ownAddresses(pid string, uid int64) ([]string, error) {
	if s.effectiveRoleOnProject(uid, pid).Rank() >= ProjectEditor.Rank() {
		return nil, nil
	}
	st, err := s.store.deliveryState(pid)
	if err != nil {
		return nil, err
	}
	return append([]string{}, s.addresses(pid, st.Doc, uid)...), nil
}

// personName is how a person is called in text for agents.
func personName(address string) string {
	if address == spec.Owner || address == "" {
		return "the owner"
	}
	return address
}

func isPersonAddress(address string) bool {
	return strings.HasPrefix(address, "@") && !slices.Contains([]string{spec.User, spec.App, spec.Events, spec.Scheduler, systemSender}, address)
}
