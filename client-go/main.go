// Package main implements a GitHub Action client that provides interactive
// terminal access to failed workflow runs via WebRTC.
//
// Commands:
//   - main:  validates inputs and saves state (GitHub Action main entry)
//   - post:  runs terminal client if workflow failed (GitHub Action post entry)
//   - index: the actual terminal client (WebRTC + PTY)
package main

import (
	"bufio"
	"context"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/creack/pty"
	"github.com/pion/webrtc/v4"
	"github.com/pquerna/otp/totp"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("Usage: client-go <main|post|index>")
	}

	cmd := os.Args[1]
	switch cmd {
	case "main":
		runMain()
	case "post":
		runPost()
	case "index":
		runIndex()
	default:
		log.Fatalf("Unknown command: %s", cmd)
	}
}

// getInput retrieves a GitHub Action input value.
// GitHub Actions passes inputs as INPUT_<NAME> environment variables.
func getInput(name string) string {
	envName := "INPUT_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
	return os.Getenv(envName)
}

// saveState persists a value to the GitHub Actions state file for use in post hooks.
// Falls back to logging when run outside of GitHub Actions.
func saveState(name, value string) {
	stateFile := os.Getenv("GITHUB_STATE")
	if stateFile == "" {
		log.Printf("saveState: %s=%s", name, value)
		return
	}

	f, err := os.OpenFile(stateFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		log.Printf("Warning: could not open state file: %v", err)
		return
	}
	defer func() { _ = f.Close() }()

	_, _ = fmt.Fprintf(f, "%s=%s\n", name, value)
}

// getState retrieves a value saved by saveState during the main hook.
// GitHub Actions passes state as STATE_<NAME> environment variables.
func getState(name string) string {
	envName := "STATE_" + strings.ToLower(name)
	return os.Getenv(envName)
}

// setFailed logs an error and exits with status 1.
func setFailed(msg string) {
	fmt.Fprintf(os.Stderr, "::error::%s\n", msg)
	os.Exit(1)
}

// warning emits a GitHub Actions warning annotation.
func warning(msg string) {
	fmt.Printf("::warning::%s\n", msg)
}

// validateOTPSecret checks that the secret is valid base32 encoding.
// It normalizes the secret by removing spaces and converting to uppercase.
func validateOTPSecret(secret string) error {
	secret = strings.ToUpper(strings.ReplaceAll(secret, " ", ""))

	if _, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret); err != nil {
		if _, err = base32.StdEncoding.DecodeString(secret); err != nil {
			return fmt.Errorf("invalid base32 encoding: %w", err)
		}
	}
	return nil
}

// validateOTP checks if the provided code is valid for the given secret.
// It allows for clock skew by checking codes within a 30-second window.
func validateOTP(secret, code string) bool {
	secret = strings.ToUpper(strings.ReplaceAll(secret, " ", ""))

	if totp.Validate(code, secret) {
		return true
	}

	// Check adjacent time windows for clock skew tolerance.
	now := time.Now()
	for _, offset := range []time.Duration{-30 * time.Second, 30 * time.Second} {
		if expected, _ := totp.GenerateCode(secret, now.Add(offset)); code == expected {
			return true
		}
	}

	return false
}

// runMain is the GitHub Action main entry point.
// It validates inputs and saves state for the post hook.
func runMain() {
	serverURL := getInput("server-url")
	timeout := getInput("timeout")
	if timeout == "" {
		timeout = "30"
	}
	otpSecret := getInput("otp-secret")

	if serverURL == "" {
		setFailed("server-url is required")
	}
	if otpSecret == "" {
		setFailed("otp-secret is required for secure terminal access")
	}
	if err := validateOTPSecret(otpSecret); err != nil {
		setFailed(fmt.Sprintf("otp-secret is invalid: %v", err))
	}

	// Persist inputs for the post hook.
	saveState("server-url", serverURL)
	saveState("timeout", timeout)
	saveState("otp-secret", otpSecret)

	fmt.Println("Terminal on Fail action registered. Will start terminal in post-job hook if workflow fails.")
	fmt.Println("OTP secret validated - browser will need to provide valid OTP code to access terminal.")
}

// runPost is the GitHub Action post hook entry point.
// It starts the terminal client when the workflow has failed.
func runPost() {
	serverURL := getState("server-url")
	timeoutStr := getState("timeout")
	otpSecret := getState("otp-secret")

	if serverURL == "" {
		warning("No server URL configured, skipping terminal")
		return
	}

	if otpSecret == "" {
		warning("No OTP secret configured, skipping terminal")
		return
	}

	timeout, _ := strconv.Atoi(timeoutStr)
	if timeout <= 0 {
		timeout = 30
	}

	fmt.Println("🖥️  Workflow failed - starting terminal session...")
	fmt.Printf("Server: %s\n", serverURL)
	fmt.Printf("Timeout: %d minutes\n", timeout)

	exe, err := os.Executable()
	if err != nil {
		setFailed(fmt.Sprintf("Failed to get executable path: %v", err))
	}

	cmd := exec.Command(exe, "index")
	cmd.Env = append(os.Environ(),
		"SERVER_URL="+serverURL,
		"OTP_SECRET="+otpSecret,
		"CONNECTION_TIMEOUT_MINUTES="+strconv.Itoa(timeout),
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin

	if err := cmd.Run(); err != nil {
		warning(fmt.Sprintf("Terminal error: %v", err))
	}
}

// runIndex runs the terminal client that establishes a WebRTC connection
// and provides PTY access to the runner.
func runIndex() {
	serverURL := os.Getenv("SERVER_URL")
	if serverURL == "" {
		serverURL = "http://localhost:7373"
	}

	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/bash"
	}

	otpSecret := os.Getenv("OTP_SECRET")
	devMode := os.Getenv("DEV_MODE") == "true"

	timeoutMinutes, _ := strconv.Atoi(os.Getenv("CONNECTION_TIMEOUT_MINUTES"))
	if timeoutMinutes <= 0 {
		timeoutMinutes = 30
	}

	log.Printf("Starting terminal client, connecting to server: %s", serverURL)

	if otpSecret == "" && !devMode {
		log.Fatal("OTP_SECRET is required for secure terminal access")
	}
	if otpSecret != "" {
		if err := validateOTPSecret(otpSecret); err != nil {
			log.Fatalf("Invalid OTP secret: %v", err)
		}
		log.Println("OTP secret configured - browser must provide valid code")
	}

	// Get OIDC token
	oidcToken, err := getOIDCToken(serverURL)
	if err != nil {
		log.Fatalf("Failed to get OIDC token: %v", err)
	}
	log.Println("Obtained OIDC token")

	config := webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{
			{URLs: []string{"stun:stun.l.google.com:19302", "stun:stun1.l.google.com:19302"}},
		},
	}

	pc, err := webrtc.NewPeerConnection(config)
	if err != nil {
		log.Fatalf("Failed to create peer connection: %v", err)
	}
	defer func() { _ = pc.Close() }()

	dc, err := pc.CreateDataChannel("terminal", nil)
	if err != nil {
		log.Fatalf("Failed to create data channel: %v", err)
	}

	var (
		iceCandidates  []map[string]string
		iceMu          sync.Mutex
		gatheringDone  = make(chan struct{})
	)

	pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate == nil {
			close(gatheringDone)
			return
		}
		iceMu.Lock()
		iceCandidates = append(iceCandidates, map[string]string{
			"candidate": candidate.ToJSON().Candidate,
			"mid":       *candidate.ToJSON().SDPMid,
		})
		iceMu.Unlock()
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		log.Fatalf("Failed to create offer: %v", err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		log.Fatalf("Failed to set local description: %v", err)
	}

	// Wait for ICE gathering with timeout.
	select {
	case <-gatheringDone:
	case <-time.After(15 * time.Second):
	}

	iceMu.Lock()
	if len(iceCandidates) == 0 {
		log.Fatal("No ICE candidates gathered after 15 seconds")
	}
	log.Printf("Gathered ICE candidates: %d", len(iceCandidates))
	candidatesCopy := make([]map[string]string, len(iceCandidates))
	copy(candidatesCopy, iceCandidates)
	iceMu.Unlock()

	if err := registerWithServer(serverURL, oidcToken, offer, candidatesCopy); err != nil {
		log.Fatalf("Failed to register: %v", err)
	}
	log.Println("Registered with server")

	var (
		ptmx                   *os.File
		otpVerified            bool
		otpValidationAttempted bool
		connectionEstablished  = make(chan struct{})
		exitChan               = make(chan int, 1)
	)

	// Connection state handler
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Printf("Connection state: %s", state)
		switch state {
		case webrtc.PeerConnectionStateConnected:
			close(connectionEstablished)
			log.Println("Browser connected - session active")
		case webrtc.PeerConnectionStateClosed, webrtc.PeerConnectionStateDisconnected, webrtc.PeerConnectionStateFailed:
			log.Println("Connection closed, exiting")
			if ptmx != nil {
				_ = ptmx.Close()
			}
			select {
			case exitChan <- 0:
			default:
			}
		}
	})

	dc.OnOpen(func() {
		log.Println("Data channel opened, waiting for OTP verification")
	})

	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		if otpVerified && ptmx != nil {
			_, _ = ptmx.Write(msg.Data)
			return
		}

		if otpValidationAttempted && !otpVerified {
			log.Println("OTP already attempted")
			select {
			case exitChan <- 15:
			default:
			}
			return
		}

		otpValidationAttempted = true

		var setupMsg struct {
			Type string `json:"type"`
			Code string `json:"code"`
			Cols int    `json:"cols"`
			Rows int    `json:"rows"`
		}

		if err := json.Unmarshal(msg.Data, &setupMsg); err != nil {
			log.Printf("Received invalid message format: %v", err)
			select {
			case exitChan <- 18:
			default:
			}
			return
		}

		if setupMsg.Type != "setup" || setupMsg.Code == "" {
			log.Println("Invalid setup message received")
			select {
			case exitChan <- 17:
			default:
			}
			return
		}

		log.Println("Received setup message, validating OTP...")

		isDevBypass := devMode && setupMsg.Code == "000000"
		otpVerified = isDevBypass || validateOTP(otpSecret, setupMsg.Code)

		if !otpVerified {
			log.Println("OTP verification failed - invalid code")
			resp, _ := json.Marshal(map[string]interface{}{
				"type":    "setup-complete",
				"success": false,
				"message": "Invalid OTP code",
			})
			_ = dc.SendText(string(resp) + "\n")
			_ = dc.Close()
			select {
			case exitChan <- 16:
			default:
			}
			return
		}

		log.Println("OTP verified successfully")

		cols, rows := setupMsg.Cols, setupMsg.Rows
		if cols <= 0 {
			cols = 80
		}
		if rows <= 0 {
			rows = 24
		}

		cwd := os.Getenv("GITHUB_WORKSPACE")
		if cwd == "" {
			cwd, _ = os.Getwd()
		}

		cmd := exec.Command(shell)
		cmd.Dir = cwd
		cmd.Env = os.Environ()

		var err error
		ptmx, err = pty.StartWithSize(cmd, &pty.Winsize{
			Cols: uint16(cols),
			Rows: uint16(rows),
		})
		if err != nil {
			log.Printf("Failed to start PTY: %v", err)
			select {
			case exitChan <- 19:
			default:
			}
			return
		}

		log.Printf("PTY started with dimensions %dx%d, PID: %d", cols, rows, cmd.Process.Pid)

		// Wait for shell to exit.
		go func() {
			_ = cmd.Wait()
			log.Println("Shell process exited, closing down")
			_ = dc.Close()
			select {
			case exitChan <- 21:
			default:
			}
		}()

		// Forward PTY output to data channel.
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := ptmx.Read(buf)
				if err != nil {
					if err != io.EOF {
						log.Printf("PTY read error: %v", err)
					}
					return
				}
				if n > 0 {
					_ = dc.SendText(string(buf[:n]))
				}
			}
		}()

		resp, _ := json.Marshal(map[string]interface{}{
			"type":    "setup-complete",
			"success": true,
		})
		_ = dc.SendText(string(resp) + "\n")

		// Show welcome message after brief delay.
		time.Sleep(time.Second)
		if ptmx != nil {
			_, _ = ptmx.Write([]byte("clear && echo \"Terminal session started. Type commands below.\"\r"))
		}
	})

	dc.OnClose(func() {
		log.Println("Data channel closed")
		if ptmx != nil {
			_ = ptmx.Close()
		}
	})

	log.Println("Connecting to signaling channel...")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go handleSignaling(ctx, serverURL, oidcToken, pc)

	log.Println("Waiting for server to signal browser ICE candidates. Press Ctrl+C to exit.")
	log.Printf("Connect at: %s", serverURL)
	log.Printf("Waiting for browser connection (timeout: %d minutes)...", timeoutMinutes)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	timeoutChan := time.After(time.Duration(timeoutMinutes) * time.Minute)

	select {
	case <-connectionEstablished:
		select {
		case code := <-exitChan:
			os.Exit(code)
		case <-sigChan:
			log.Println("Received signal, exiting")
			os.Exit(0)
		}
	case <-timeoutChan:
		log.Printf("No connection established within %d minutes, exiting", timeoutMinutes)
		os.Exit(0)
	case <-sigChan:
		log.Println("Received signal, exiting")
		os.Exit(0)
	case code := <-exitChan:
		os.Exit(code)
	}
}

// getOIDCToken retrieves a GitHub Actions OIDC token for authentication.
// In dev mode, it returns a mock token for local testing.
func getOIDCToken(serverURL string) (string, error) {
	if os.Getenv("DEV_MODE") == "true" {
		actor := os.Getenv("GITHUB_ACTOR")
		if actor == "" {
			actor = os.Getenv("USER")
		}
		if actor == "" {
			actor = "devuser"
		}
		repo := os.Getenv("GITHUB_REPOSITORY")
		if repo == "" {
			repo = "dev/repo"
		}
		runID := os.Getenv("GITHUB_RUN_ID")
		if runID == "" {
			runID = fmt.Sprintf("%d", time.Now().UnixNano()%10000)
		}
		log.Printf("DEV MODE: Using mock token for actor=%s", actor)
		return fmt.Sprintf("dev:%s:%s:%s", actor, repo, runID), nil
	}

	requestURL := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL")
	requestToken := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")

	if requestURL == "" || requestToken == "" {
		return "", fmt.Errorf("OIDC token not available. Ensure the workflow has 'id-token: write' permission")
	}

	// Add audience parameter to the request URL.
	if !strings.Contains(requestURL, "?") {
		requestURL += "?audience=" + serverURL
	} else {
		requestURL += "&audience=" + serverURL
	}

	req, err := http.NewRequest("GET", requestURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+requestToken)
	req.Header.Set("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("failed to get OIDC token: %d %s", resp.StatusCode, string(body))
	}

	var result struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	return result.Value, nil
}

// registerWithServer sends the WebRTC offer and ICE candidates to the signaling server.
func registerWithServer(serverURL, oidcToken string, offer webrtc.SessionDescription, iceCandidates []map[string]string) error {
	body, err := json.Marshal(map[string]interface{}{
		"ice": iceCandidates,
		"offer": map[string]string{
			"type": offer.Type.String(),
			"sdp":  offer.SDP,
		},
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequest("POST", serverURL+"/api/runner/register", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+oidcToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("registration failed: %d - %s", resp.StatusCode, string(body))
	}

	return nil
}

// handleSignaling connects to the server's SSE endpoint and processes
// WebRTC signaling messages (answers and ICE candidates).
func handleSignaling(ctx context.Context, serverURL, oidcToken string, pc *webrtc.PeerConnection) {
	var retryCount int
	maxRetries := 3
	initialBackoff := time.Second

	remoteDescriptionSet := false
	var pendingCandidates []struct {
		Candidate string
		Mid       string
	}
	var candidatesMu sync.Mutex

	for retryCount < maxRetries {
		select {
		case <-ctx.Done():
			return
		default:
		}

		req, err := http.NewRequest("GET", serverURL+"/api/runner/signal", nil)
		if err != nil {
			log.Printf("Failed to create SSE request: %v", err)
			return
		}
		req = req.WithContext(ctx)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", "Bearer "+oidcToken)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			retryCount++
			backoff := initialBackoff * time.Duration(1<<(retryCount-1))
			log.Printf("SSE connection failed (attempt %d/%d): %v", retryCount, maxRetries, err)
			log.Printf("Retrying in %v...", backoff)
			time.Sleep(backoff)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			retryCount++
			backoff := initialBackoff * time.Duration(1<<(retryCount-1))
			log.Printf("SSE connection failed (attempt %d/%d): status %d", retryCount, maxRetries, resp.StatusCode)
			log.Printf("Retrying in %v...", backoff)
			time.Sleep(backoff)
			continue
		}

		retryCount = 0
		log.Println("SSE channel connected")

		reader := bufio.NewReader(resp.Body)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				log.Printf("SSE read error: %v", err)
				_ = resp.Body.Close()
				break
			}

			line = strings.TrimRightFunc(line, unicode.IsSpace)
			if !strings.HasPrefix(line, "data: ") {
				continue
			}

			data := strings.TrimPrefix(line, "data: ")

			var msg struct {
				Type   string `json:"type"`
				Answer *struct {
					Type string `json:"type"`
					SDP  string `json:"sdp"`
				} `json:"answer"`
				Candidate string `json:"candidate"`
				Mid       string `json:"mid"`
			}

			if err := json.Unmarshal([]byte(data), &msg); err != nil {
				log.Printf("Failed to parse SSE message: %v", err)
				continue
			}

			candidatesMu.Lock()
			switch msg.Type {
			case "answer":
				if msg.Answer != nil {
					log.Println("Setting remote description (answer)")
					sdpType := webrtc.SDPTypeAnswer
					if err := pc.SetRemoteDescription(webrtc.SessionDescription{
						Type: sdpType,
						SDP:  msg.Answer.SDP,
					}); err != nil {
						log.Printf("Failed to set remote description: %v", err)
					} else {
						remoteDescriptionSet = true
						// Process pending candidates
						if len(pendingCandidates) > 0 {
							log.Printf("Processing %d queued ICE candidates", len(pendingCandidates))
							for _, c := range pendingCandidates {
								mid := c.Mid
								if err := pc.AddICECandidate(webrtc.ICECandidateInit{
									Candidate: c.Candidate,
									SDPMid:    &mid,
								}); err != nil {
									log.Printf("Failed to add queued ICE candidate: %v", err)
								}
							}
							pendingCandidates = nil
						}
					}
				}
			case "candidate":
				if msg.Candidate != "" {
					if remoteDescriptionSet {
						mid := msg.Mid
						if err := pc.AddICECandidate(webrtc.ICECandidateInit{
							Candidate: msg.Candidate,
							SDPMid:    &mid,
						}); err != nil {
							log.Printf("Failed to add ICE candidate: %v", err)
						}
					} else {
						log.Println("Queuing ICE candidate (remote description not set yet)")
						pendingCandidates = append(pendingCandidates, struct {
							Candidate string
							Mid       string
						}{msg.Candidate, msg.Mid})
					}
				}
			}
			candidatesMu.Unlock()
		}
	}

	log.Printf("SSE connection failed after %d attempts", maxRetries)
	os.Exit(1)
}
