package main

import (
	"testing"
	"time"
)

func TestTakeoverHandoff(t *testing.T) {
	e := newEnv(t, 30*time.Second)
	drive := e.newDrive("Shared Playlists")
	e.expect(201, e.admin, "POST", "/api/v1/users", map[string]any{"username": "bob", "password": "bob-pass-1234", "role": "admin"})
	bob := e.expect(200, "", "POST", "/api/v1/auth/login", map[string]any{"username": "bob", "password": "bob-pass-1234"})["token"].(string)

	// Admin's Mac holds the drive.
	att := e.expect(201, e.admin, "POST", "/api/v1/drives/"+drive+"/attach", map[string]any{"client_id": "mac-a", "client_name": "Studio Mac"})
	sid := att["session"].(map[string]any)["session_id"].(string)

	// Bob asks. He sees who has it.
	st := e.expect(202, bob, "POST", "/api/v1/drives/"+drive+"/takeover", map[string]any{"client_id": "mac-b", "client_name": "Bob's MacBook"})
	if st["state"] != "pending" || st["holder"].(map[string]any)["client_name"] != "Studio Mac" || st["holder"].(map[string]any)["user"] != "admin" {
		t.Fatalf("pending request should show the holder: %v", st)
	}
	// The drive list shows the request too.
	if dv := e.expect(200, bob, "GET", "/api/v1/drives/"+drive, nil); dv["takeover"].(map[string]any)["by_user"] != "bob" {
		t.Fatalf("drive should show the pending takeover: %v", dv["takeover"])
	}
	// The holder's poll sees it.
	ss := e.expect(200, e.admin, "GET", "/api/v1/sessions/"+sid+"/status", nil)
	if tk := ss["takeover"].(map[string]any); tk["by_user"] != "bob" || tk["by_client_name"] != "Bob's MacBook" || tk["force"] != false {
		t.Fatalf("holder should see the request: %v", ss)
	}
	// The holder keeps it; Bob is told why.
	e.expect(200, e.admin, "POST", "/api/v1/sessions/"+sid+"/takeover/decline", map[string]any{"reason": "Exporting a playlist right now"})
	if st := e.expect(200, bob, "GET", "/api/v1/drives/"+drive+"/takeover?client_id=mac-b", nil); st["state"] != "declined" || st["message"] != "Exporting a playlist right now" {
		t.Fatalf("declined request: %v", st)
	}
	// Bob insists. A forced request cannot be declined.
	if st := e.expect(202, bob, "POST", "/api/v1/drives/"+drive+"/takeover", map[string]any{"client_id": "mac-b", "client_name": "Bob's MacBook", "force": true}); st["request"].(map[string]any)["force"] != true {
		t.Fatalf("forced request: %v", st)
	}
	e.expect(409, e.admin, "POST", "/api/v1/sessions/"+sid+"/takeover/decline", map[string]any{})
	// The holder's app ejects and releases cleanly: Bob gets a drive that needs no repair.
	e.expect(200, e.admin, "POST", "/api/v1/sessions/"+sid+"/release", map[string]any{"clean": true})
	if st := e.expect(200, bob, "GET", "/api/v1/drives/"+drive+"/takeover?client_id=mac-b", nil); st["state"] != "free" {
		t.Fatalf("after release the drive is free: %v", st)
	}
	attB := e.expect(201, bob, "POST", "/api/v1/drives/"+drive+"/attach", map[string]any{"client_id": "mac-b", "client_name": "Bob's MacBook"})
	if attB["session"].(map[string]any)["needs_check"] != false {
		t.Fatal("a clean handover must not need a check")
	}
	bobSid := attB["session"].(map[string]any)["session_id"].(string)

	// Now Bob's Mac stops answering (asleep, app quit, offline). The request runs out and
	// the server hands the drive over anyway.
	takeoverWait, takeoverForceWait = 300*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { takeoverWait, takeoverForceWait = 30*time.Second, 10*time.Second })
	e.expect(202, e.admin, "POST", "/api/v1/drives/"+drive+"/takeover", map[string]any{"client_id": "mac-a", "client_name": "Studio Mac"})
	if st := e.expect(200, e.admin, "GET", "/api/v1/drives/"+drive+"/takeover?client_id=mac-a", nil); st["state"] != "pending" {
		t.Fatalf("still pending before the deadline: %v", st)
	}
	time.Sleep(400 * time.Millisecond)
	if st := e.expect(200, e.admin, "GET", "/api/v1/drives/"+drive+"/takeover?client_id=mac-a", nil); st["state"] != "free" {
		t.Fatalf("an unanswered request is forced at its deadline: %v", st)
	}
	// Bob's session is over and his app is told who took it.
	e.expect(409, bob, "POST", "/api/v1/sessions/"+bobSid+"/heartbeat", nil)
	ss = e.expect(200, bob, "GET", "/api/v1/sessions/"+bobSid+"/status", nil)
	if ss["active"] != false || ss["closed_reason"] != "taken_over" || ss["taken_over"].(map[string]any)["by"] != "admin" {
		t.Fatalf("old holder should learn it was taken over: %v", ss)
	}
	// The new holder gets it straight away, flagged for a check and repair.
	attA := e.expect(201, e.admin, "POST", "/api/v1/drives/"+drive+"/attach", map[string]any{"client_id": "mac-a", "client_name": "Studio Mac"})
	if attA["session"].(map[string]any)["needs_check"] != true {
		t.Fatal("a forced handover must ask the new holder to check the filesystem")
	}
	// A request for a drive you already hold is a no-op.
	if st := e.expect(200, e.admin, "POST", "/api/v1/drives/"+drive+"/takeover", map[string]any{"client_id": "mac-a"}); st["state"] != "yours" {
		t.Fatalf("own drive: %v", st)
	}
}
