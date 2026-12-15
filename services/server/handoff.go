package main

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/palermostest25/DriveRelay/packages/lease"
	"github.com/palermostest25/DriveRelay/packages/store"
)

// Handing a drive from one computer to another.
//
// The requester asks for the drive. The holder's app sees the request on its next
// status poll and ejects safely if nothing is using the volume; if something is (say a
// rekordbox export), the person at that Mac decides. A request that is not answered by
// its deadline, or a forced one whose short grace period ran out, ends the holder's
// session on the server; the drive is then flagged needs_check and the next client
// checks and repairs it.

var (
	takeoverWait      = 30 * time.Second // holder has this long to eject or answer
	takeoverForceWait = 10 * time.Second // forced: holder gets a moment to unmount first
)

type takeoverReq struct {
	ID            string `json:"id"`
	DriveID       string `json:"drive_id"`
	ByUserID      string `json:"by_user_id"`
	ByUser        string `json:"by_user"`
	ByClientID    string `json:"-"`
	ByClientName  string `json:"by_client_name"`
	Force         bool   `json:"force"`
	State         string `json:"state"` // pending, declined
	Reason        string `json:"reason,omitempty"`
	HolderSession string `json:"-"`
	CreatedMs     int64  `json:"created_at_ms"`
	DeadlineMs    int64  `json:"deadline_ms"`
	// RemainingMs is filled in on copies handed out, so clients need not trust their clock.
	RemainingMs int64 `json:"remaining_ms"`
}

func (t *takeoverReq) snapshot() *takeoverReq {
	c := *t
	c.RemainingMs = max(c.DeadlineMs-time.Now().UnixMilli(), 0)
	return &c
}

type holderView struct {
	User       string `json:"user,omitempty"`
	ClientName string `json:"client_name,omitempty"`
	SinceMs    int64  `json:"since_ms,omitempty"`
	ReadOnly   bool   `json:"read_only"`
	Attached   bool   `json:"attached"`
}

func (a *App) holderOf(driveID string) *holderView {
	lv := a.live(driveID)
	if lv == nil {
		return nil
	}
	return &holderView{User: lv.userName, ClientName: lv.clientName, SinceMs: lv.since.UnixMilli(), ReadOnly: lv.readOnly, Attached: lv.attached()}
}

func (a *App) pendingTakeover(driveID string) *takeoverReq {
	a.handoffMu.Lock()
	defer a.handoffMu.Unlock()
	if t := a.takeovers[driveID]; t != nil {
		return t.snapshot()
	}
	return nil
}

// finishTakeover drops a request once its requester (or anyone) got the drive.
func (a *App) finishTakeover(driveID, userID string) {
	a.handoffMu.Lock()
	defer a.handoffMu.Unlock()
	if t := a.takeovers[driveID]; t != nil {
		delete(a.takeovers, driveID)
		if t.ByUserID != userID {
			a.log.Info("takeover request superseded", "drive", driveID)
		}
	}
}

type takeoverStatus struct {
	State   string       `json:"state"` // free, yours, pending, declined, busy
	Message string       `json:"message,omitempty"`
	Holder  *holderView  `json:"holder,omitempty"`
	Request *takeoverReq `json:"request,omitempty"`
	Lease   *lease.Lease `json:"lease,omitempty"`
	Drive   *store.Drive `json:"-"`
}

// takeoverState evaluates a drive for a requester, forcing the handover when a request
// has run past its deadline.
func (a *App) takeoverState(ctx context.Context, d *store.Drive, u *store.User, clientID string) (*takeoverStatus, error) {
	l, err := a.leases.Current(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	st := &takeoverStatus{Lease: l, Holder: a.holderOf(d.ID)}
	switch {
	case l.State == lease.Free || l.State == lease.Fenced:
		a.finishTakeover(d.ID, u.ID)
		st.State = "free"
		return st, nil
	case l.HolderUser == u.ID && l.HolderClient == clientID:
		st.State = "yours"
		return st, nil
	case l.HolderUser == "system":
		st.State = "busy"
		st.Message = "The server is busy with this drive (snapshot, backup or check). Try again in a moment."
		return st, nil
	}
	t := a.pendingTakeover(d.ID)
	if t == nil || t.ByClientID != clientID {
		st.State = "none"
		return st, nil
	}
	st.Request = t
	if t.State == "declined" && !t.Force {
		st.State = "declined"
		st.Message = t.Reason
		return st, nil
	}
	if time.Now().UnixMilli() >= t.DeadlineMs {
		if err := a.forceTakeover(ctx, d.ID, t); err != nil {
			return nil, err
		}
		st.State = "free"
		st.Holder = nil
		return st, nil
	}
	st.State = "pending"
	return st, nil
}

// forceTakeover ends the holder's session: its data plane is cut (after flushing what
// reached the server), the session is closed as "taken_over", and the drive is freed with
// needs_check set so the next client repairs it.
func (a *App) forceTakeover(ctx context.Context, driveID string, t *takeoverReq) error {
	l, err := a.leases.Current(ctx, driveID)
	if err != nil {
		return err
	}
	if l.State != lease.Active {
		return nil
	}
	from := ""
	if lv := a.live(driveID); lv != nil && lv.epoch == l.Epoch {
		from = lv.userName
		_ = a.closeLive(driveID)
	}
	_, _ = a.db.ExecContext(ctx, `UPDATE sessions SET closed_at=?, close_reason='taken_over' WHERE drive_id=? AND closed_at IS NULL`, time.Now().Unix(), driveID)
	if err := a.leases.Release(ctx, driveID, l.Epoch, false); err != nil && err != lease.ErrStale {
		return err
	}
	if _, err := a.leases.Recover(ctx, driveID); err != nil {
		return err
	}
	a.emit("drive.taken_over", driveID, t.ByUserID, map[string]any{"by": t.ByUser, "by_client": t.ByClientName, "from": from, "forced": t.Force})
	return nil
}

// POST /drives/{id}/takeover {client_id, client_name, force}
func (a *App) requestTakeover(w http.ResponseWriter, r *http.Request) {
	d, acc, ok := a.driveFor(w, r)
	if !ok {
		return
	}
	var req struct {
		ClientID   string `json:"client_id"`
		ClientName string `json:"client_name"`
		Force      bool   `json:"force"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	if req.ClientID == "" {
		writeErr(w, 400, "client_id is required")
		return
	}
	if acc != "write" {
		writeErr(w, 403, "you need write access to this drive to take it over")
		return
	}
	u := user(r)
	st, err := a.takeoverState(r.Context(), d, u, req.ClientID)
	if err != nil {
		a.fail(w, err)
		return
	}
	if st.State != "none" && st.State != "pending" && st.State != "declined" {
		writeJSON(w, 200, st)
		return
	}
	now := time.Now()
	wait := takeoverWait
	if req.Force {
		wait = takeoverForceWait
	}
	a.handoffMu.Lock()
	t := a.takeovers[d.ID]
	if t == nil || t.ByClientID != req.ClientID {
		t = &takeoverReq{ID: store.NewID(), DriveID: d.ID, CreatedMs: now.UnixMilli()}
		a.takeovers[d.ID] = t
	}
	t.ByUserID, t.ByUser, t.ByClientID = u.ID, u.Username, req.ClientID
	t.ByClientName = strings.TrimSpace(req.ClientName)
	if req.Force && !t.Force {
		t.Force = true
	}
	if t.State != "pending" || req.Force {
		t.State, t.Reason = "pending", ""
		t.DeadlineMs = now.Add(wait).UnixMilli()
	}
	if lv := a.live(d.ID); lv != nil {
		t.HolderSession = lv.sessionID
	}
	c := t.snapshot()
	a.handoffMu.Unlock()

	a.emit("drive.takeover_requested", d.ID, u.ID, map[string]any{"by": u.Username, "by_client": c.ByClientName, "force": c.Force})
	st.State, st.Request = "pending", c
	writeJSON(w, 202, st)
}

// GET /drives/{id}/takeover?client_id= : the requester polls; this is also where an
// unanswered request is forced once its deadline has passed.
func (a *App) takeoverStatusHandler(w http.ResponseWriter, r *http.Request) {
	d, _, ok := a.driveFor(w, r)
	if !ok {
		return
	}
	st, err := a.takeoverState(r.Context(), d, user(r), r.URL.Query().Get("client_id"))
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 200, st)
}

// DELETE /drives/{id}/takeover?client_id= : the requester gave up.
func (a *App) cancelTakeover(w http.ResponseWriter, r *http.Request) {
	d, _, ok := a.driveFor(w, r)
	if !ok {
		return
	}
	cid := r.URL.Query().Get("client_id")
	a.handoffMu.Lock()
	if t := a.takeovers[d.ID]; t != nil && t.ByClientID == cid {
		delete(a.takeovers, d.ID)
	}
	a.handoffMu.Unlock()
	w.WriteHeader(204)
}

// GET /sessions/{id}/status : polled by the holder every couple of seconds. Tells it about
// takeover requests, and why its session ended if it did.
func (a *App) sessionStatus(w http.ResponseWriter, r *http.Request) {
	s, ok := a.ownedSession(w, r)
	if !ok {
		return
	}
	out := map[string]any{"active": s.ClosedAt == nil}
	if s.ClosedAt != nil {
		out["closed_reason"] = s.CloseReason
	}
	if t := a.pendingTakeover(s.DriveID); t != nil && s.ClosedAt == nil && t.State == "pending" {
		out["takeover"] = t
	} else if s.CloseReason == "taken_over" {
		// Tell the old holder who took it, from the latest event.
		if evs, err := a.db.RecentEvents(r.Context(), s.DriveID, 20); err == nil {
			for _, e := range evs {
				if e.Type == "drive.taken_over" {
					out["taken_over"] = e.Data
					break
				}
			}
		}
	}
	writeJSON(w, 200, out)
}

// POST /sessions/{id}/takeover/decline {reason} : the holder keeps the drive.
func (a *App) declineTakeover(w http.ResponseWriter, r *http.Request) {
	s, ok := a.ownedSession(w, r)
	if !ok {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	a.handoffMu.Lock()
	t := a.takeovers[s.DriveID]
	if t == nil || t.State != "pending" {
		a.handoffMu.Unlock()
		writeErr(w, 404, "no pending takeover request")
		return
	}
	if t.Force {
		a.handoffMu.Unlock()
		writeErr(w, 409, "this takeover was forced and cannot be declined")
		return
	}
	t.State = "declined"
	t.Reason = strings.TrimSpace(req.Reason)
	if t.Reason == "" {
		t.Reason = "They are still using the drive."
	}
	by := t.ByUser
	a.handoffMu.Unlock()
	a.emit("drive.takeover_declined", s.DriveID, s.UserID, map[string]any{"requested_by": by, "reason": req.Reason})
	writeJSON(w, 200, map[string]any{"declined": true})
}

// POST /drives/{id}/check-result {ok, repaired, detail} : the client that checked (and
// if needed repaired) the filesystem reports back. ok clears needs_check.
func (a *App) checkResult(w http.ResponseWriter, r *http.Request) {
	d, acc, ok := a.driveFor(w, r)
	if !ok {
		return
	}
	if acc != "write" {
		writeErr(w, 403, "write access required")
		return
	}
	var req struct {
		OK       bool   `json:"ok"`
		Repaired bool   `json:"repaired"`
		Detail   string `json:"detail"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	if len(req.Detail) > 4000 {
		req.Detail = req.Detail[:4000]
	}
	data := map[string]any{"ok": req.OK, "repaired": req.Repaired, "detail": req.Detail, "by": "client"}
	if req.OK {
		if err := a.db.SetNeedsCheck(r.Context(), d.ID, false); err != nil {
			a.fail(w, err)
			return
		}
		a.emit("drive.checked", d.ID, user(r).ID, data)
	} else {
		a.emit("drive.check_failed", d.ID, user(r).ID, data)
	}
	writeJSON(w, 200, map[string]any{"needs_check": !req.OK})
}
