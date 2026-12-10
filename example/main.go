// serv1: the "legacy" users service, written in Go. Its behaviour is the
// contract that serv2 (Python) must keep.
package main

import (
	"cmp"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

type User struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Email     string `json:"email"`
	Role      string `json:"role"`
	Active    bool   `json:"active"`
	CreatedAt string `json:"created_at"`
}

var (
	mu    sync.Mutex
	users = []User{
		{1, "Ada Lovelace", "ada@example.com", "admin", true, "2024-01-10T09:00:00Z"},
		{2, "Grace Hopper", "grace@example.com", "member", true, "2024-02-14T10:30:00Z"},
		{3, "Alan Turing", "alan@example.com", "member", false, "2024-03-01T12:00:00Z"},
		{4, "Katherine Johnson", "katherine@example.com", "member", true, "2024-04-22T08:15:00Z"},
		{5, "Linus Torvalds", "linus@example.com", "viewer", true, "2024-05-30T16:45:00Z"},
	}
	nextID = 6
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-API-Version", "1")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// GET /v1/users?page_size=N&cursor=C — cursor is the offset of the next page.
func listUsers(w http.ResponseWriter, r *http.Request) {
	pageSize, offset := 10, 0
	if s := r.URL.Query().Get("page_size"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 50 {
			writeError(w, 400, "INVALID_ARGUMENT", "page_size must be between 1 and 50")
			return
		}
		pageSize = n
	}
	if s := r.URL.Query().Get("cursor"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			writeError(w, 400, "INVALID_ARGUMENT", "invalid cursor")
			return
		}
		offset = n
	}

	mu.Lock()
	defer mu.Unlock()
	end := min(offset+pageSize, len(users))
	items := []User{}
	if offset < len(users) {
		items = users[offset:end]
	}
	var next *string
	if end < len(users) {
		s := strconv.Itoa(end)
		next = &s
	}
	writeJSON(w, 200, map[string]any{"items": items, "next_cursor": next, "total": len(users)})
}

func getUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeError(w, 400, "INVALID_ARGUMENT", "id must be an integer")
		return
	}
	mu.Lock()
	defer mu.Unlock()
	for _, u := range users {
		if u.ID == id {
			writeJSON(w, 200, u)
			return
		}
	}
	writeError(w, 404, "NOT_FOUND", "user not found")
}

func createUser(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name  string `json:"name"`
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, 400, "INVALID_ARGUMENT", "body must be a JSON object")
		return
	}
	if in.Name == "" || in.Email == "" {
		writeError(w, 400, "INVALID_ARGUMENT", "name and email are required")
		return
	}
	if in.Role == "" {
		in.Role = "member"
	}
	mu.Lock()
	defer mu.Unlock()
	u := User{nextID, in.Name, in.Email, in.Role, true, time.Now().UTC().Format(time.RFC3339)}
	nextID++
	users = append(users, u)
	writeJSON(w, 201, u)
}

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", health)
	mux.HandleFunc("GET /v1/users", listUsers)
	mux.HandleFunc("GET /v1/users/{id}", getUser)
	mux.HandleFunc("POST /v1/users", createUser)

	// Loopback only by default: this is a demo, not something to expose.
	// HOST=0.0.0.0 to listen on every interface (e.g. inside a container).
	host := cmp.Or(os.Getenv("HOST"), "127.0.0.1")
	go serveGRPC(host + ":" + cmp.Or(os.Getenv("GRPC_PORT"), "9091"))

	addr := host + ":" + cmp.Or(os.Getenv("PORT"), "8081")
	log.Println("serv1 (Go) HTTP listening on", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}
