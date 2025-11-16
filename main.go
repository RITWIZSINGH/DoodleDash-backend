package main

import (
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
)

// -------------- WebSocket / Room Types ------------------

type Client struct {
	conn   *websocket.Conn
	send   chan []byte
	room   *Room
	name   string
	userID string
}

type Room struct {
	Code    string
	clients map[*Client]bool

	broadcast chan []byte
	register  chan *Client
	unregister chan *Client
}

type RoomManager struct {
	mu    sync.RWMutex
	rooms map[string]*Room
}

var manager = &RoomManager{
	rooms: make(map[string]*Room),
}

func (rm *RoomManager) GetOrCreateRoom(code string) *Room {
	rm.mu.Lock()
	defer rm.mu.Unlock()

	if room, ok := rm.rooms[code]; ok {
		return room
	}

	room := &Room{
		Code:       code,
		clients:    make(map[*Client]bool),
		broadcast:  make(chan []byte),
		register:   make(chan *Client),
		unregister: make(chan *Client),
	}
	rm.rooms[code] = room
	go room.run()
	return room
}

func (rm *RoomManager) GetRoom(code string) (*Room, bool) {
	rm.mu.RLock()
	defer rm.mu.RUnlock()
	r, ok := rm.rooms[code]
	return r, ok
}

func (r *Room) run() {
	for {
		select {
		case client := <-r.register:
			r.clients[client] = true

		case client := <-r.unregister:
			if _, ok := r.clients[client]; ok {
				delete(r.clients, client)
				close(client.send)
			}

		case message := <-r.broadcast:
			for c := range r.clients {
				select {
				case c.send <- message:
				default:
					// If send channel is full, drop client
					close(c.send)
					delete(r.clients, c)
				}
			}
		}
	}
}

// -------------- WebSocket Setup ------------------

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		// For development, allow all. In prod, restrict by origin.
		return true
	},
}

// Incoming / outgoing message shape

type Message struct {
	Type   string          `json:"type"`             // "chat", "draw", "system", "guess"
	Room   string          `json:"room,omitempty"`   // room code
	Sender string          `json:"sender,omitempty"` // username
	Data   json.RawMessage `json:"data,omitempty"`   // arbitrary JSON payload
	Time   int64           `json:"time"`             // unix millis
}

// -------------- HTTP Handlers ------------------

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
}

func roomInfoHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	code := vars["code"]

	room, ok := manager.GetRoom(code)
	if !ok {
		http.Error(w, "room not found", http.StatusNotFound)
		return
	}

	type resp struct {
		Code        string `json:"code"`
		PlayerCount int    `json:"playerCount"`
	}

	out := resp{
		Code:        room.Code,
		PlayerCount: len(room.clients),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func wsHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	code := vars["code"]

	username := r.URL.Query().Get("name")
	if username == "" {
		username = "Player"
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("websocket upgrade error:", err)
		return
	}

	room := manager.GetOrCreateRoom(code)

	client := &Client{
		conn:   conn,
		send:   make(chan []byte, 256),
		room:   room,
		name:   username,
		userID: "", // you can generate one if needed
	}

	room.register <- client

	// Announce join
	joinMsg := Message{
		Type:   "system",
		Room:   code,
		Sender: "system",
		Time:   time.Now().UnixMilli(),
		Data:   json.RawMessage(`{"event":"join","name":"` + username + `"}`),
	}
	if b, err := json.Marshal(joinMsg); err == nil {
		room.broadcast <- b
	}

	go client.writePump()
	client.readPump()
}

func (c *Client) readPump() {
	defer func() {
		c.room.unregister <- c
		c.conn.Close()
	}()

	c.conn.SetReadLimit(5120)
	c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	for {
		_, msgBytes, err := c.conn.ReadMessage()
		if err != nil {
			log.Println("read error:", err)
			break
		}

		var msg Message
		if err := json.Unmarshal(msgBytes, &msg); err != nil {
			log.Println("invalid message:", err)
			continue
		}

		msg.Room = c.room.Code
		msg.Sender = c.name
		msg.Time = time.Now().UnixMilli()

		out, err := json.Marshal(msg)
		if err != nil {
			log.Println("marshal error:", err)
			continue
		}

		c.room.broadcast <- out
	}
}

func (c *Client) writePump() {
	ticker := time.NewTicker(30 * time.Second)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()

	for {
		select {
		case message, ok := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if !ok {
				// channel closed
				c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, message); err != nil {
				return
			}
		case <-ticker.C:
			// send ping
			c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// -------------- main() ------------------

func main() {
	r := mux.NewRouter()

	r.HandleFunc("/health", healthHandler).Methods("GET")
	r.HandleFunc("/rooms/{code}", roomInfoHandler).Methods("GET")
	r.HandleFunc("/ws/{code}", wsHandler)

	addr := ":8080"
	log.Println("Backend running on", addr)
	if err := http.ListenAndServe(addr, r); err != nil {
		log.Fatal("ListenAndServe:", err)
	}
}
