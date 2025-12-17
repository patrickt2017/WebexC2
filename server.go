package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tejzpr/webex-go-sdk/v2"
	"github.com/tejzpr/webex-go-sdk/v2/memberships"
	"github.com/tejzpr/webex-go-sdk/v2/messages"
	"github.com/tejzpr/webex-go-sdk/v2/people"
	"github.com/tejzpr/webex-go-sdk/v2/rooms"

	"github.com/joho/godotenv"
)

/* Agent Structs and Global Variables */
type C2Agent struct {
	ID           string
	WebexSpaceID string
	CreatedAt    time.Time
	LastSeen     time.Time
	Hostname     string
	IPAddress    string
	Status       string
	LastCmdID    string
}

var (
	// C2 Operator Webex Access Token
	accessToken string

	// Bot Information (API key)	
	botName     string
	botEmail    string

	// C2 Operator Identity (obtained from GetMe() using the user token)
	c2Operator      *people.Person 
	c2OperatorEmail string 

	// The room where the agent sends its initial "CONNECT" message
	controllerRoomID string 

	agentRegistry = struct {
		sync.RWMutex
		agents          map[string]*C2Agent // agentID -> agent
		spaceToAgent    map[string]string   // spaceID -> agentID
		hostnameToAgent map[string]string   // hostname -> agentID
	}{
		agents:          make(map[string]*C2Agent),
		spaceToAgent:    make(map[string]string),
		hostnameToAgent: make(map[string]string),
	}

	appLogger *log.Logger
	webexClient *webex.WebexClient
)

/* Helper Functions */
func setupLogger() error {
	if err := os.MkdirAll("logs", 0755); err != nil {
        return fmt.Errorf("failed to create log directory: %v", err)
    }
    logFile := fmt.Sprintf("logs/server-%s.log", time.Now().Format("2006-01-02"))
    file, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
    if err != nil {
        return fmt.Errorf("failed to open log file: %v", err)
    }
    
    appLogger = log.New(os.Stdout, "", log.Ldate|log.Ltime|log.Lshortfile)
    appLogger.SetOutput(file)
    appLogger.SetFlags(log.Ldate | log.Ltime | log.Lshortfile)
    
    return nil
}

func generateAgentID() string {
	bytes := make([]byte, 8)
    if _, err := rand.Read(bytes); err != nil {
        return fmt.Sprintf("AG-%d", time.Now().UnixNano())
    }
    return "AG-" + hex.EncodeToString(bytes)
}

func sendMessage(client *webex.WebexClient, roomID string, text string) bool {
	message := &messages.Message{
		RoomID: roomID,
		Text:   text,
	}

	_, err := client.Messages().Create(message)
	if err != nil {
		appLogger.Printf("Error sending message to room %s: %v", roomID, err)
		return false
	}
	return true
}

func GetAgentByID(agentID string) (*C2Agent, bool) {
	agentRegistry.RLock()
	defer agentRegistry.RUnlock()
	agent, exists := agentRegistry.agents[agentID]
	return agent, exists
}

/* Agent Communication Handlers */
func handleAgentConnection(client *webex.WebexClient, message messages.Message) {
	messageAge := time.Since(*message.Created)
	if messageAge > 20*time.Second {
		appLogger.Printf("Skipping old message from %s (age: %v)", *message.Created, messageAge)
		return
	}

	parts := strings.Fields(message.Text)
	if len(parts) < 3 {
		sendMessage(client, message.RoomID,
			"[-] Invalid format. Use: CONNECT <hostname> <ip_address>")
		return
	}

	command := strings.ToUpper(parts[0])
	if command != "CONNECT" {
		return
	}

	hostname := parts[1]
	ipAddress := parts[2]

	if existingAgentID, exists := agentRegistry.hostnameToAgent[hostname]; exists {
		existingAgent, _ := GetAgentByID(existingAgentID)
		appLogger.Printf("Hostname %s already connected as agent %s in space %s. Skipping new connection.",
			hostname, existingAgentID, existingAgent.WebexSpaceID)
		return
	}

	// Create a new 1-to-1 room
	agentID := generateAgentID()
	room := &rooms.Room{
		Title: agentID,
	}
	createdRoom, err := client.Rooms().Create(room)
	if err != nil {
		appLogger.Printf("Error creating room for agent %s: %v", agentID, err)
		return
	}
	spaceID := createdRoom.ID

	// Add the bot's email to the room for control
	membership := &memberships.Membership{
		RoomID:      createdRoom.ID,
		PersonEmail: botEmail,
	}

	if _, err := client.Memberships().Create(membership); err != nil {
		appLogger.Printf("Error adding C2 Operator to agent room %s: %v", agentID, err)
		return
	}
	appLogger.Printf("[+] New agent registered: %s (%s) in space %s",
		agentID, hostname, spaceID)

	// Create and register agent
	agent := &C2Agent{
		ID:           agentID,
		WebexSpaceID: spaceID,
		CreatedAt:    time.Now(),
		LastSeen:     time.Now(),
		Hostname:     hostname,
		IPAddress:    ipAddress,
		Status:       "active",
		LastCmdID:    "",
	}

	agentRegistry.Lock()
	agentRegistry.agents[agentID] = agent
	agentRegistry.spaceToAgent[spaceID] = agentID
	agentRegistry.hostnameToAgent[hostname] = agentID
	agentRegistry.Unlock()

	// Send SUCCESS message back to the agent's initial room
	welcomeMsg := fmt.Sprintf("SUCCESS - %s - %s", agentID, spaceID)
	sendMessage(client, message.RoomID, welcomeMsg)
}

func handleAgentDisconnection(client *webex.WebexClient, agentID string) bool {
	agentRegistry.Lock()
	defer agentRegistry.Unlock()

	agent, exists := agentRegistry.agents[agentID]
	if !exists {
		appLogger.Printf("Received DISCONNECT for unknown agent ID: %s", agentID)
		return false
	}

	appLogger.Printf("Agent %s (%s) reported DISCONNECT. Cleaning up.", agentID, agent.Hostname)

	// Remove from all maps
	delete(agentRegistry.spaceToAgent, agent.WebexSpaceID)
	delete(agentRegistry.hostnameToAgent, agent.Hostname)
	delete(agentRegistry.agents, agentID)

	// Optional: Delete the dedicated agent room
	// client.Rooms().Delete(agent.WebexSpaceID)

	return true
}

func handleControllerRoomMessage(client *webex.WebexClient, message messages.Message) {
	// Only handle messages sent by the bot
	if message.PersonEmail != botEmail {
		return
	}

	text := strings.TrimSpace(message.Text)

	// Only handle CONNECT messages in the main controller room
	if strings.HasPrefix(strings.ToUpper(text), "CONNECT") {
		handleAgentConnection(client, message)
	}

	// Add other commands here if necessary
}

func handleAgentRoomMessage(client *webex.WebexClient, message messages.Message, roomID string, agentID string) {
	text := strings.TrimSpace(message.Text)
	
	agent, exists := GetAgentByID(agentID)
	if !exists {
		appLogger.Printf("Received message in space %s for unknown agent ID: %s", roomID, agentID)
		return
	}
    // Update last seen time and status
	agent.LastSeen = time.Now()
	agent.Status = "active"

	// Message is from the agent
	if message.PersonEmail == botEmail {
		parts := strings.Fields(strings.ToUpper(text))

		// DISCONNECT (Agent disconnects)
		if len(parts) >= 2 && parts[1] == "DISCONNECT" {
			if handleAgentDisconnection(client, agentID) {
				// FIX: Notify the C2 Operator (not the bot)
				msg := fmt.Sprintf("DISCONNECTED - %s (%s)", agentID, agent.Hostname)
				sendMessage(client, controllerRoomID, msg)
			}
		}

		// Add other commands here if necessary

		appLogger.Printf("Operator command received from the agent %s: %s", agentID, text)
	}
}

func DeleteRoom(client *webex.WebexClient, roomID string) {
	err := client.Rooms().Delete(roomID)
	if err != nil {
		appLogger.Printf("Error deleting room %s: %v", roomID, err)
		return
	}
	appLogger.Printf("Room %s deleted successfully", roomID)
}

func CleanUp(client *webex.WebexClient) {
	appLogger.Println("[*] Cleaning up previous C2 rooms...")
	
	options := &rooms.ListOptions{
		Max: 100,
	}
	page, err := client.Rooms().List(options)
	if err != nil {
		appLogger.Fatalf("Error listing rooms during cleanup: %v", err)
	}

	for _, r := range page.Items {
		if strings.HasPrefix(r.Title, "AG-") {
			DeleteRoom(client, r.ID)
		}
	}
	appLogger.Println("[+] Room cleanup done!")
}

/* Polling and Main Loop */
func pollRoom(ctx context.Context, client *webex.WebexClient, roomID string, handler func(*webex.WebexClient, messages.Message)) {
    latestProcessedMessageID := make(map[string]string) 
    
    roomTitle := ""
    if r, err := client.Rooms().Get(roomID); err == nil {
        roomTitle = r.Title
    }

	for {
		select {
		case <-ctx.Done():
			appLogger.Printf("[*] Polling loop for room %s (%s) stopping.", roomTitle, roomID)
			return 
		default:
			time.Sleep(1 * time.Second) 
		}

		options := &messages.ListOptions{
			RoomID: roomID,
			Max:    1,
		}
		page, err := client.Messages().List(options)
		if err != nil {
			appLogger.Printf("Error listing messages in room %s: %v", roomID, err)
			continue
		}

		if len(page.Items) == 0 {
			continue
		}

		latestMessage := page.Items[0]

		if latestProcessedMessageID[roomID] == latestMessage.ID {
			continue
		}

		handler(client, latestMessage)
		latestProcessedMessageID[roomID] = latestMessage.ID
	}
}

func pollAgentRooms(ctx context.Context, client *webex.WebexClient) {
	for {
		select {
		case <-ctx.Done():
			appLogger.Println("[*] Agent room polling stopping.")
			return
		default:
			time.Sleep(5 * time.Second)
		}
        
        agentRegistry.RLock()
        activeAgents := make([]*C2Agent, 0, len(agentRegistry.agents))
        for _, agent := range agentRegistry.agents {
            activeAgents = append(activeAgents, agent)
        }
        agentRegistry.RUnlock()

        for _, agent := range activeAgents {
            roomID := agent.WebexSpaceID
            
            options := &messages.ListOptions{
                RoomID: roomID,
                Max:    1,
            }
            page, err := client.Messages().List(options)
            if err != nil {
                appLogger.Printf("Error listing messages in agent room %s: %v", roomID, err)
                continue
            }

            if len(page.Items) == 0 {
                continue
            }

            latestMessage := page.Items[0]

            if agent.LastCmdID == latestMessage.ID {
                continue
            }

            handleAgentRoomMessage(client, latestMessage, roomID, agent.ID)
            
            agentRegistry.Lock()
            agent.LastCmdID = latestMessage.ID
            agentRegistry.Unlock()
        }
	}
}

func main() {
	if err := setupLogger(); err != nil {
		fmt.Printf("CRITICAL: Failed to setup logger: %v\n", err)
		os.Exit(1)
	}

	// Load .env file
	err := godotenv.Load() 
    if err != nil {
        fmt.Printf("[!] No .env file found, relying on real env vars\n")
		os.Exit(1)
    }

	accessToken = os.Getenv("WEBEX_ACCESS_TOKEN")
    botName     = os.Getenv("WEBEX_BOT_NAME")
    botEmail    = os.Getenv("WEBEX_BOT_EMAIL")

	// Initiate Webex Client
	appLogger.Println("[*] Creating Webex Client...")
	webexClient, err := webex.NewClient(accessToken, nil)
	if err != nil {
		appLogger.Fatalf("Error creating client: %v", err)
	}

	// Get the C2 Operator details
	c2Operator, err = webexClient.People().GetMe()
	if err != nil {
		appLogger.Fatalf("Error getting C2 Operator details: %v", err)
	}
	appLogger.Println("[+] Authenticated as C2 Operator: ", c2Operator.DisplayName)
	
	c2OperatorEmail = c2Operator.Emails[0] 

	// Clean up previous room history
	CleanUp(webexClient)

	// Locate the 1-to-1 room with the C2 bot
	options1 := &rooms.ListOptions{
		Max: 10,
	}
	page1, err := webexClient.Rooms().List(options1)
	if err != nil {
		appLogger.Fatalf("Error listing rooms: %v", err)
	}

	// Find the designated controller room (e.g., titled "Controller Room")
	for _, r := range page1.Items {
		if r.Title == botName { // 1:1 room title = bot name
			controllerRoomID = r.ID
			break
		}
	}

	if controllerRoomID == "" {
		appLogger.Fatal("[-] Could not find the main controller room. Please ensure the bot is in a 1:1 space with the C2 operator.")
	}
	appLogger.Println("[+] Main Controller Room ID: ", controllerRoomID)

	// Graceful Shutdown Setup
	ctx, cancel := context.WithCancel(context.Background())
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)

	// Start Polling Goroutines
	go pollRoom(ctx, webexClient, controllerRoomID, handleControllerRoomMessage)
	go pollAgentRooms(ctx, webexClient)

	appLogger.Println("[*] Server ready. Blocking for shutdown signal...")

	// Blocking on Signal
	sig := <-quit 

	// Cleanup and Exit
	appLogger.Printf("[!] Caught signal: %s. Initiating graceful shutdown...", sig)
	cancel() // Cancel the context to stop all polling goroutines
	
	time.Sleep(2 * time.Second) 

	appLogger.Println("[*] All goroutines stopped. Server exiting.")
}