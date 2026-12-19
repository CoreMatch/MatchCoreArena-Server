//go:build e2e

package e2e_test

import (
	"fmt"
	"testing"
	"time"

	"MatchCoreArena-Server/config"
)

func TestBedWarsRoomLifecycle(t *testing.T) {
	const alice = "20000000000040008000000000000001"
	const bob = "20000000000040008000000000000002"
	const rooms = "/api/matchmaking/rooms/e2e-sub-1"
	env := setupEnv(t, func(cfg *config.AppConfig) {
		cfg.Matchmaking.BaseRatingWindow = 1000
		cfg.Matchmaking.BedWars = &config.BedWarsConfig{
			PublicJoinTarget: config.JoinTargetConfig{Host: "public-velocity.example.com", Port: 25565},
			GameVersion:      "1.8.8",
		}
		cfg.Matchmaking.Servers[0].Rooms = cfg.Matchmaking.Servers[0].Rooms[:1]
	})

	request := func(method, path, token string, body any, want int) map[string]any {
		t.Helper()
		status, envelope := doJSON(t, env, method, path, token, body)
		if status != want {
			t.Fatalf("%s %s: HTTP %d, want %d: %v", method, path, status, want, envelope)
		}
		return envelope
	}
	current := func() []any {
		return dataArray(t, request("GET", rooms, reporterToken, nil, 200))
	}
	waitRoom := func(state string) map[string]any {
		t.Helper()
		for deadline := time.Now().Add(7 * time.Second); time.Now().Before(deadline); {
			rows := current()
			if state == "" && len(rows) == 0 {
				return nil
			}
			if len(rows) == 1 {
				room := rows[0].(map[string]any)
				if room["state"] == state {
					return room
				}
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatalf("missing room in state %q: %v", state, current())
		return nil
	}
	queue := func() map[string]any {
		for uid, profile := range map[int64]string{201: alice, 202: bob} {
			request("POST", "/api/matchmaking/join", userToken(uid),
				map[string]any{"match_type": "1v1", "profile_uuid": profile}, 201)
		}
		return waitRoom("waiting")
	}
	nextID := 0
	event := func(room map[string]any, action string, present, reconnectable []string) map[string]any {
		t.Helper()
		nextID++
		return dataMap(t, request("POST", rooms+"/events", reporterToken, map[string]any{
			"event_id": fmt.Sprintf("ac000000-0000-4000-8000-%012d", nextID),
			"group_id": room["group_id"], "revision": room["revision"], "room": room["room"],
			"action": action, "present": present, "reconnectable": reconnectable,
		}, 200))
	}
	expire := func(room map[string]any) {
		t.Helper()
		if _, err := env.db.Exec("UPDATE matchmaking_room_lifecycle SET join_deadline = NOW() - INTERVAL 1 SECOND WHERE group_id = ?", room["group_id"]); err != nil {
			t.Fatal(err)
		}
	}
	report := func(room map[string]any, want int) map[string]any {
		payload := matchReport(alice, bob)
		payload["matchmaking_group_id"] = room["group_id"]
		return request("POST", "/api/matches", reporterToken, payload, want)
	}
	rejoin := func(room map[string]any, uid int64, want int) map[string]any {
		return request("GET", fmt.Sprintf("/api/matchmaking/rejoin/%d", jsonInt(t, room, "group_id")), userToken(uid), nil, want)
	}

	request("GET", rooms, userToken(201), nil, 403)
	if envelope := request("POST", "/api/matchmaking/join", userToken(201),
		map[string]any{"match_type": "1v1"}, 400); envelope["code"] != "mca_bedwars_profile_required" {
		t.Fatalf("missing profile code = %v, want mca_bedwars_profile_required", envelope["code"])
	}
	if envelope := request("POST", "/api/matchmaking/join", userToken(201),
		map[string]any{"match_type": "1v1", "profile_uuid": bob}, 403); envelope["code"] != "mca_bedwars_profile_not_owned" {
		t.Fatalf("foreign profile code = %v, want mca_bedwars_profile_not_owned", envelope["code"])
	}
	room := queue()
	data := dataMap(t, rejoin(room, 201, 200))
	if data["profile_uuid"] != alice ||
		data["public_join_target"].(map[string]any)["host"] != "public-velocity.example.com" {
		t.Fatalf("invalid launch destination or identity: %v", data)
	}
	assignment := dataMap(t, request("GET", "/api/matchmaking/assignment/"+alice, reporterToken, nil, 200))
	if assignment["server"] != "e2e-sub-1" || assignment["join_target"].(map[string]any)["host"] != "10.99.0.1" || assignment["profile_uuid"] != alice {
		t.Fatalf("invalid proxy destination or bound profile: %v", assignment)
	}
	room = event(room, "start", []string{alice}, nil)
	if room["ready"] != false || room["state"] != "waiting" {
		t.Fatalf("a partial roster could start: %v", room)
	}
	expire(room)
	room = waitRoom("cancelled")
	rejoin(room, 201, 404)
	report(room, 409)
	event(room, "reset", nil, nil)
	waitRoom("")

	room = queue()
	before := room
	room = event(room, "presence", []string{alice, bob}, nil)
	if room["ready"] != true {
		t.Fatalf("complete roster did not become ready: %v", room)
	}
	stale := event(before, "presence", []string{alice}, nil)
	if stale["revision"] != room["revision"] || stale["ready"] != true {
		t.Fatalf("stale occupancy replaced a newer snapshot: %v", stale)
	}
	expire(room)
	room = event(room, "start", []string{alice, bob}, nil)
	if room["state"] != "starting" {
		t.Fatalf("full roster lost its countdown: %v", room)
	}
	room = event(room, "started", []string{alice, bob}, nil)
	if room["state"] != "running" {
		t.Fatalf("game did not enter running state: %v", room)
	}
	room = event(room, "presence", []string{bob}, []string{alice})
	rejoin(room, 201, 200)
	room = event(room, "presence", []string{bob}, nil)
	rejoin(room, 201, 404)
	report(room, 201)
	room = waitRoom("finished")
	event(room, "reset", nil, nil)
	waitRoom("")

	room = queue()
	room = event(room, "start", []string{alice, bob}, nil)
	room = event(room, "started", []string{alice, bob}, nil)
	room = event(room, "recovery", nil, nil)
	if room["state"] != "cancelled" || room["requires_template"] != true || room["reset_confirmed"] != false {
		t.Fatalf("lost game must hold the room for clean-template recovery: %v", room)
	}
	if envelope := report(room, 409); envelope["code"] != "mca_bedwars_room_inactive" {
		t.Fatalf("lost game could settle or returned an unrelated failure: %v", envelope)
	}
	rejoin(room, 201, 404)
	event(room, "reset", nil, nil)
	waitRoom("")
}
