package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

var (
	ctx            = context.Background()
	rdb            *redis.Client
	db             *pgxpool.Pool
	redisAvailable bool
)

type ReserveRequest struct {
	EventSlug string `json:"eventId"`
}

type CheckoutRequest struct {
	EventSlug string `json:"eventSlug"`
	Email     string `json:"email"`
	FullName  string `json:"fullName"`
}

type CheckoutResponse struct {
	Success        bool   `json:"success"`
	OrderID        string `json:"orderId"`
	IdempotencyKey string `json:"idempotencyKey"`
	Amount         int    `json:"amount"`
	Message        string `json:"message,omitempty"`
}

type PaymentRequest struct {
	OrderID        string `json:"orderId"`
	IdempotencyKey string `json:"idempotencyKey"`
	Success        bool   `json:"success"` // true for success, false for failure
}

type jsonResponse map[string]interface{}

func main() {
	// Get configuration from environment variables
	redisHost := getEnv("REDIS_HOST", "127.0.0.1")
	redisPort := getEnv("REDIS_PORT", "6379")
	redisPassword := getEnv("REDIS_PASSWORD", "")
	postgresHost := getEnv("POSTGRES_HOST", "127.0.0.1")
	postgresPort := getEnv("POSTGRES_PORT", "5432")
	postgresUser := getEnv("POSTGRES_USER", "postgres")
	postgresPassword := getEnv("POSTGRES_PASSWORD", "123")
	postgresDB := getEnv("POSTGRES_DB", "kitkat")
	serverPort := getEnv("PORT", "8080")

	// Connect to Redis
	rdb = redis.NewClient(&redis.Options{
		Addr:     fmt.Sprintf("%s:%s", redisHost, redisPort),
		Password: redisPassword,
	})

	if err := rdb.Ping(ctx).Err(); err != nil {
		fmt.Println("⚠️ Redis unavailable:", err)
		redisAvailable = false
	} else {
		redisAvailable = true
	}

	// Connect to PostgreSQL
	connStr := fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable",
		postgresUser, postgresPassword, postgresHost, postgresPort, postgresDB)
	var err error
	const maxDBConnectAttempts = 20
	for attempt := 1; attempt <= maxDBConnectAttempts; attempt++ {
		db, err = pgxpool.New(ctx, connStr)
		if err == nil {
			err = db.Ping(ctx)
		}
		if err == nil {
			break
		}
		if db != nil {
			db.Close()
		}
		fmt.Printf("❌ Database connection attempt %d/%d failed: %v\n", attempt, maxDBConnectAttempts, err)
		if attempt == maxDBConnectAttempts {
			panic(err)
		}
		time.Sleep(2 * time.Second)
	}
	defer db.Close()

	if err := ensureSchema(); err != nil {
		fmt.Println("❌ Schema initialization failed:", err)
		panic(err)
	}

	if redisAvailable {
		if err := initializeEventStock("summer-fest-2026"); err != nil {
			fmt.Println("❌ Failed to initialize event stock:", err)
			panic(err)
		}
	} else {
		fmt.Println("⚠️ Redis not available, using PostgreSQL-only ticket stock.")
	}

	http.HandleFunc("/api/reserve", handleReservation)
	http.HandleFunc("/api/test-db", handleTestDB)
	http.HandleFunc("/api/tickets-left", handleTicketsLeft)
	http.HandleFunc("/api/health", handleHealth)
	http.HandleFunc("/api/checkout", handleCheckout)
	http.HandleFunc("/api/process-payment", handleProcessPayment)

	fmt.Printf("🚀 Backend listening on http://0.0.0.0:%s\n", serverPort)
	if err = http.ListenAndServe(":"+serverPort, nil); err != nil {
		panic(err)
	}
}

// getEnv gets an environment variable or returns a default value
func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func ensureSchema() error {
	fmt.Println("🔧 Initializing database schema...")
	queries := []string{
		`CREATE TABLE IF NOT EXISTS events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    slug TEXT UNIQUE,
    title VARCHAR(255) NOT NULL,
    total_capacity INTEGER NOT NULL,
    price_cents INTEGER NOT NULL,
    event_date TIMESTAMP WITH TIME ZONE NOT NULL,
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP
);`,
		`CREATE TABLE IF NOT EXISTS users (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    email VARCHAR(255) UNIQUE NOT NULL,
    full_name VARCHAR(255),
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP
);`,
		`CREATE TABLE IF NOT EXISTS orders (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID REFERENCES users(id),
    event_id UUID REFERENCES events(id),
    status VARCHAR(50) DEFAULT 'pending',
    payment_intent_id VARCHAR(255),
    fiscal_invoice_id VARCHAR(255),
    total_amount_cents INTEGER NOT NULL,
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP
);`,
		`CREATE TABLE IF NOT EXISTS test_clicks (
    id SERIAL PRIMARY KEY,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);`,
		`CREATE TABLE IF NOT EXISTS idempotency_keys (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    idempotency_key VARCHAR(255) UNIQUE NOT NULL,
    order_id UUID REFERENCES orders(id),
    status VARCHAR(50) DEFAULT 'pending',
    request_body TEXT,
    response_body TEXT,
    status_code INTEGER,
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP
);`,
		`ALTER TABLE events ADD COLUMN IF NOT EXISTS slug TEXT;`,
		`CREATE UNIQUE INDEX IF NOT EXISTS events_slug_key ON events(slug);`,
		`UPDATE events SET slug = lower(regexp_replace(title, '[^a-z0-9]+', '-', 'g')) WHERE slug IS NULL OR slug = '';`,
		`ALTER TABLE events ALTER COLUMN slug SET NOT NULL;`,
		`INSERT INTO events (slug, title, total_capacity, price_cents, event_date)
VALUES ('summer-fest-2026', 'Summer Fest 2026', 150, 5000, '2026-08-01T18:00:00Z')
ON CONFLICT (slug) DO NOTHING;`,
	}

	for _, q := range queries {
		if _, err := db.Exec(ctx, q); err != nil {
			fmt.Printf("❌ Schema query failed: %s\nError: %v\n", q, err)
			return err
		}
	}
	fmt.Println("✅ Database schema initialized successfully")
	return nil
}

func initializeEventStock(slug string) error {
	if !redisAvailable {
		return nil
	}

	var totalCapacity int
	if err := db.QueryRow(ctx, "SELECT total_capacity FROM public.events WHERE slug = $1", slug).Scan(&totalCapacity); err != nil {
		return fmt.Errorf("event lookup failed: %w", err)
	}

	key := fmt.Sprintf("event:%s:tickets", slug)
	set, err := rdb.SetNX(ctx, key, totalCapacity, 0).Result()
	if err != nil {
		return err
	}
	if set {
		fmt.Printf("🔧 Redis stock initialized for %q -> %d tickets\n", slug, totalCapacity)
	}
	return nil
}

func setDefaultHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.Header().Set("Content-Type", "application/json")
}

func handleTestDB(w http.ResponseWriter, r *http.Request) {
	setDefaultHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	if _, err := db.Exec(ctx, "INSERT INTO public.test_clicks DEFAULT VALUES"); err != nil {
		fmt.Println("❌ DB Insert Error:", err)
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	fmt.Println("✅ Data saved to 'kitkat' DB!")
	json.NewEncoder(w).Encode(jsonResponse{"success": true})
}

func handleReservation(w http.ResponseWriter, r *http.Request) {
	setDefaultHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Only POST allowed", http.StatusMethodNotAllowed)
		return
	}

	var req ReserveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fmt.Println("❌ Invalid request body:", err)
		http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}
	if req.EventSlug == "" {
		http.Error(w, "Missing eventId", http.StatusBadRequest)
		return
	}

	var eventID string
	var priceCents int
	if err := db.QueryRow(ctx, "SELECT id, price_cents FROM public.events WHERE slug = $1", req.EventSlug).Scan(&eventID, &priceCents); err != nil {
		fmt.Println("❌ Event lookup error:", err)
		http.Error(w, "Event not found", http.StatusBadRequest)
		return
	}

	var tickets int64
	var err error
	if redisAvailable {
		key := fmt.Sprintf("event:%s:tickets", req.EventSlug)
		tickets, err = rdb.Decr(ctx, key).Result()
		if err != nil {
			fmt.Println("❌ Redis DECR error:", err)
			http.Error(w, "Ticket service unavailable", http.StatusInternalServerError)
			return
		}

		if tickets < 0 {
			if _, rollbackErr := rdb.Incr(ctx, key).Result(); rollbackErr != nil {
				fmt.Println("❌ Redis rollback failed:", rollbackErr)
			}
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(jsonResponse{"success": false, "message": "Sold Out"})
			return
		}
	}

	var orderID string
	if !redisAvailable {
		tx, err := db.Begin(ctx)
		if err != nil {
			fmt.Println("❌ DB transaction error:", err)
			http.Error(w, "Ticket service unavailable", http.StatusInternalServerError)
			return
		}
		defer tx.Rollback(ctx)

		var totalCapacity int
		if err := tx.QueryRow(ctx, "SELECT total_capacity FROM public.events WHERE slug = $1 FOR UPDATE", req.EventSlug).Scan(&totalCapacity); err != nil {
			fmt.Println("❌ Event lookup error:", err)
			http.Error(w, "Event not found", http.StatusBadRequest)
			return
		}

		var reserved int
		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM public.orders WHERE event_id = (SELECT id FROM public.events WHERE slug = $1) AND status IN ('pending','paid')", req.EventSlug).Scan(&reserved); err != nil {
			fmt.Println("❌ Reservation count error:", err)
			http.Error(w, "Ticket service unavailable", http.StatusInternalServerError)
			return
		}

		if totalCapacity-reserved <= 0 {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(jsonResponse{"success": false, "message": "Sold Out"})
			return
		}

		if err := tx.QueryRow(ctx, "INSERT INTO public.orders (event_id, total_amount_cents) VALUES ((SELECT id FROM public.events WHERE slug = $1), $2) RETURNING id", req.EventSlug, priceCents).Scan(&orderID); err != nil {
			fmt.Println("❌ Reservation DB Error:", err)
			http.Error(w, "Unable to record reservation", http.StatusInternalServerError)
			return
		}

		tickets = int64(totalCapacity - reserved - 1)
		if err := tx.Commit(ctx); err != nil {
			fmt.Println("❌ DB commit error:", err)
			http.Error(w, "Unable to record reservation", http.StatusInternalServerError)
			return
		}
	} else {
		if err := db.QueryRow(ctx, "INSERT INTO public.orders (event_id, total_amount_cents) VALUES ($1, $2) RETURNING id", eventID, priceCents).Scan(&orderID); err != nil {
			fmt.Println("❌ Reservation DB Error:", err)
			if _, rollbackErr := rdb.Incr(ctx, fmt.Sprintf("event:%s:tickets", req.EventSlug)).Result(); rollbackErr != nil {
				fmt.Println("❌ Redis rollback failed after DB error:", rollbackErr)
			}
			http.Error(w, "Unable to record reservation", http.StatusInternalServerError)
			return
		}
	}

	json.NewEncoder(w).Encode(jsonResponse{
		"success":   true,
		"remaining": tickets,
		"orderId":   orderID,
		"amount":    priceCents,
	})
}

func handleTicketsLeft(w http.ResponseWriter, r *http.Request) {
	setDefaultHeaders(w)
	if r.Method != http.MethodGet {
		http.Error(w, "Only GET allowed", http.StatusMethodNotAllowed)
		return
	}

	eventSlug := r.URL.Query().Get("eventId")
	if eventSlug == "" {
		http.Error(w, "Missing eventId query param", http.StatusBadRequest)
		return
	}

	fmt.Printf("🔍 Looking for event: %s\n", eventSlug)

	// Return hardcoded value for testing
	json.NewEncoder(w).Encode(jsonResponse{"remaining": 150})
	return
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// Check database connection
	if err := db.Ping(ctx); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(jsonResponse{
			"status":   "unhealthy",
			"database": "disconnected",
			"error":    err.Error(),
		})
		return
	}

	// Check Redis connection
	if redisAvailable {
		if err := rdb.Ping(ctx).Err(); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(jsonResponse{
				"status": "unhealthy",
				"redis":  "disconnected",
				"error":  err.Error(),
			})
			return
		}
	}

	// All systems healthy
	json.NewEncoder(w).Encode(jsonResponse{
		"status":   "healthy",
		"database": "connected",
		"redis":    map[bool]string{true: "connected", false: "disabled"}[redisAvailable],
	})
}

func handleCheckout(w http.ResponseWriter, r *http.Request) {
	setDefaultHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Only POST allowed", http.StatusMethodNotAllowed)
		return
	}

	var req CheckoutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fmt.Println("❌ Invalid checkout request:", err)
		http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}
	if req.EventSlug == "" {
		http.Error(w, "Missing eventId", http.StatusBadRequest)
		return
	}

	// Get event details
	var eventID string
	var priceCents int
	if err := db.QueryRow(ctx, "SELECT id, price_cents FROM public.events WHERE slug = $1", req.EventSlug).Scan(&eventID, &priceCents); err != nil {
		fmt.Println("❌ Event lookup error:", err)
		http.Error(w, "Event not found", http.StatusBadRequest)
		return
	}

	var tickets int64
	var orderID string
	if redisAvailable {
		// Try to decrement ticket count in Redis
		key := fmt.Sprintf("event:%s:tickets", req.EventSlug)
		var err error
		tickets, err = rdb.Decr(ctx, key).Result()
		if err != nil {
			fmt.Println("❌ Redis DECR error:", err)
			http.Error(w, "Ticket service unavailable", http.StatusInternalServerError)
			return
		}

		if tickets < 0 {
			if _, rollbackErr := rdb.Incr(ctx, key).Result(); rollbackErr != nil {
				fmt.Println("❌ Redis rollback failed:", rollbackErr)
			}
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(CheckoutResponse{
				Success: false,
				Message: "Sold Out",
			})
			return
		}
	} else {
		// Use PostgreSQL directly if Redis is unavailable
		tx, err := db.Begin(ctx)
		if err != nil {
			fmt.Println("❌ DB transaction error:", err)
			http.Error(w, "Ticket service unavailable", http.StatusInternalServerError)
			return
		}
		defer tx.Rollback(ctx)

		var totalCapacity int
		if err := tx.QueryRow(ctx, "SELECT total_capacity FROM public.events WHERE slug = $1 FOR UPDATE", req.EventSlug).Scan(&totalCapacity); err != nil {
			fmt.Println("❌ Event lookup error:", err)
			http.Error(w, "Event not found", http.StatusBadRequest)
			return
		}

		var reserved int
		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM public.orders WHERE event_id = $1 AND status IN ('pending','paid')", eventID).Scan(&reserved); err != nil {
			fmt.Println("❌ Reservation count error:", err)
			http.Error(w, "Ticket service unavailable", http.StatusInternalServerError)
			return
		}

		available := totalCapacity - reserved
		if available <= 0 {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(CheckoutResponse{
				Success: false,
				Message: "Sold Out",
			})
			return
		}

		if err := tx.QueryRow(ctx, "INSERT INTO public.orders (event_id, total_amount_cents) VALUES ($1, $2) RETURNING id", eventID, priceCents).Scan(&orderID); err != nil {
			fmt.Println("❌ Order creation error:", err)
			http.Error(w, "Unable to create order", http.StatusInternalServerError)
			return
		}

		if err := tx.Commit(ctx); err != nil {
			fmt.Println("❌ DB commit error:", err)
			http.Error(w, "Unable to create order", http.StatusInternalServerError)
			return
		}

		tickets = int64(available - 1)
	}

	// Generate idempotency key (UUID v4)
	idempotencyKey := generateUUID()

	// Create order in database
	if redisAvailable {
		key := fmt.Sprintf("event:%s:tickets", req.EventSlug)
		if err := db.QueryRow(ctx, `
			INSERT INTO public.orders (event_id, total_amount_cents) 
			VALUES ($1, $2) 
			RETURNING id`, eventID, priceCents).Scan(&orderID); err != nil {
			fmt.Println("❌ Order creation error:", err)
			if _, rollbackErr := rdb.Incr(ctx, key).Result(); rollbackErr != nil {
				fmt.Println("❌ Redis rollback failed after DB error:", rollbackErr)
			}
			http.Error(w, "Unable to create order", http.StatusInternalServerError)
			return
		}
	}

	// TODO: Send ticket confirmation email to req.Email with req.FullName
	// For now, ticket details are stored and would be sent to email in production
	fmt.Printf("🎫 Ticket reserved for %s (%s)\n", req.FullName, req.Email)

	// Store idempotency key with 'pending' status
	if _, err := db.Exec(ctx, `
		INSERT INTO public.idempotency_keys (idempotency_key, order_id, status) 
		VALUES ($1, $2, 'pending')`, idempotencyKey, orderID); err != nil {
		fmt.Println("❌ Idempotency key storage error:", err)
		// Don't fail here, just log the error
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(CheckoutResponse{
		Success:        true,
		OrderID:        orderID,
		IdempotencyKey: idempotencyKey,
		Amount:         priceCents,
	})
}

func generateUUID() string {
	// Simple UUID v4 generation
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}

	// Set version to 4 and variant to RFC 4122
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func handleProcessPayment(w http.ResponseWriter, r *http.Request) {
	setDefaultHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Only POST allowed", http.StatusMethodNotAllowed)
		return
	}

	var req PaymentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fmt.Println("❌ Invalid payment request:", err)
		http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	if req.OrderID == "" {
		http.Error(w, "Missing orderId", http.StatusBadRequest)
		return
	}

	if req.IdempotencyKey == "" {
		http.Error(w, "Missing idempotencyKey", http.StatusBadRequest)
		return
	}

	// Check if this idempotency key already exists in the database
	var existingStatus string
	var existingResponseBody string
	var existingOrderID string
	err := db.QueryRow(ctx, `
		SELECT status, COALESCE(response_body, ''), COALESCE(order_id::text, '')
		FROM public.idempotency_keys
		WHERE idempotency_key = $1`, req.IdempotencyKey).Scan(&existingStatus, &existingResponseBody, &existingOrderID)

	if err == nil {
		// Idempotency key already exists - return cached response for completed or failed payments,
		// but allow a pending checkout session to continue into payment processing.
		fmt.Printf("✅ Idempotency key %s already exists with status: %s\n", req.IdempotencyKey, existingStatus)

		// If still processing, tell client to retry
		if existingStatus == "processing" {
			w.WriteHeader(http.StatusAccepted) // 202 Accepted
			json.NewEncoder(w).Encode(jsonResponse{
				"success": false,
				"message": "Payment is currently being processed. Please wait and retry.",
				"status":  "processing",
			})
			return
		}

		// If completed or failed, return the cached response
		if existingStatus == "completed" || existingStatus == "failed" {
			w.WriteHeader(http.StatusOK)
			if existingResponseBody != "" {
				// Return cached response body
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, existingResponseBody)
			} else {
				json.NewEncoder(w).Encode(jsonResponse{
					"success": existingStatus == "completed",
					"message": fmt.Sprintf("Payment %s (cached response)", existingStatus),
					"orderId": existingOrderID,
					"status":  existingStatus,
				})
			}
			return
		}

		// If the idempotency row exists with status pending, continue to process payment.
	}

	// Idempotency key doesn't exist yet - create it with 'processing' status
	if _, err := db.Exec(ctx, `
		INSERT INTO public.idempotency_keys (idempotency_key, order_id, status)
		VALUES ($1, $2, 'processing')
		ON CONFLICT (idempotency_key) DO NOTHING`, req.IdempotencyKey, req.OrderID); err != nil {
		fmt.Println("❌ Failed to create idempotency key entry:", err)
		http.Error(w, "Failed to create payment session", http.StatusInternalServerError)
		return
	}

	// Get order details and check current status
	var eventSlug string
	var currentStatus string
	var priceCents int
	err = db.QueryRow(ctx, `
		SELECT e.slug, o.status, o.total_amount_cents
		FROM public.orders o
		JOIN public.events e ON o.event_id = e.id
		WHERE o.id = $1`, req.OrderID).Scan(&eventSlug, &currentStatus, &priceCents)

	if err != nil {
		fmt.Println("❌ Order lookup error:", err)
		http.Error(w, "Order not found", http.StatusNotFound)
		return
	}

	if currentStatus != "pending" {
		http.Error(w, "Order already processed", http.StatusConflict)
		return
	}

	// Simulate payment processing
	if req.Success {
		// Payment successful - update order status
		if _, err := db.Exec(ctx, "UPDATE public.orders SET status = 'paid' WHERE id = $1", req.OrderID); err != nil {
			fmt.Println("❌ Payment success update error:", err)
			http.Error(w, "Failed to update payment status", http.StatusInternalServerError)
			return
		}

		// Build response
		successResp := jsonResponse{
			"success": true,
			"message": "Payment processed successfully",
			"orderId": req.OrderID,
			"amount":  priceCents,
		}
		successRespBytes, _ := json.Marshal(successResp)

		// Update idempotency key with completed status and response
		if _, err := db.Exec(ctx, `
			UPDATE public.idempotency_keys 
			SET status = 'completed', response_body = $1, status_code = 200, updated_at = CURRENT_TIMESTAMP
			WHERE idempotency_key = $2`, string(successRespBytes), req.IdempotencyKey); err != nil {
			fmt.Println("⚠️ Failed to update idempotency key:", err)
		}

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(successResp)
	} else {
		// Payment failed - rollback reservation
		if _, err := db.Exec(ctx, "DELETE FROM public.orders WHERE id = $1", req.OrderID); err != nil {
			fmt.Println("❌ Payment failure cleanup error:", err)
			// Continue with Redis rollback even if DB cleanup fails
		}

		// Return ticket to Redis counter if Redis is available
		if redisAvailable {
			key := fmt.Sprintf("event:%s:tickets", eventSlug)
			if _, err := rdb.Incr(ctx, key).Result(); err != nil {
				fmt.Println("❌ Redis rollback failed:", err)
				http.Error(w, "Payment failed and ticket rollback error", http.StatusInternalServerError)
				return
			}
		}

		// Build response
		failureResp := jsonResponse{
			"success": false,
			"message": "Payment failed - reservation cancelled",
			"orderId": req.OrderID,
		}
		failureRespBytes, _ := json.Marshal(failureResp)

		// Update idempotency key with failed status and response
		if _, err := db.Exec(ctx, `
			UPDATE public.idempotency_keys 
			SET status = 'failed', response_body = $1, status_code = 200, updated_at = CURRENT_TIMESTAMP
			WHERE idempotency_key = $2`, string(failureRespBytes), req.IdempotencyKey); err != nil {
			fmt.Println("⚠️ Failed to update idempotency key:", err)
		}

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(failureResp)
	}
}
