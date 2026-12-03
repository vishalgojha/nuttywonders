package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// External read-only API for the owner's assistant (Instinct).
// Bearer key auth, GET only, rate limited, contacts masked unless the key allows them.

const externalPrefix = "nw_live_"

type apiKeyRow struct {
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	KeyPrefix    string     `json:"key_prefix"`
	ShowContacts bool       `json:"show_contacts"`
	CreatedAt    time.Time  `json:"created_at"`
	LastUsedAt   *time.Time `json:"last_used_at"`
	RevokedAt    *time.Time `json:"revoked_at"`
}

func hashAPIKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func newAPIKey() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return externalPrefix + hex.EncodeToString(buf), nil
}

func (s *Server) onOwnerHost(r *http.Request) bool {
	base, err := url.Parse(s.cfg.PublicBaseURL)
	if err != nil || base.Host == "" {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(r.Header.Get("X-NW-Origin-Host")))
	return host == strings.ToLower(base.Host)
}

type externalHandler func(http.ResponseWriter, *http.Request, apiKeyRow)

func (s *Server) requireAPIKey(name string, next externalHandler) http.HandlerFunc {
	inner := func(w http.ResponseWriter, r *http.Request) {
		// Owner-side only: the storefront nginx forwards the original Host, and
		// only app.<domain> (the owner workspace) may reach this API.
		if !s.onOwnerHost(r) {
			http.NotFound(w, r)
			return
		}
		header := r.Header.Get("Authorization")
		token := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
		if !strings.HasPrefix(header, "Bearer ") || !strings.HasPrefix(token, externalPrefix) {
			writeError(w, http.StatusUnauthorized, "send your NuttyWonders key as 'Authorization: Bearer nw_live_...'")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		q := url.Values{}
		q.Set("select", "id,name,key_prefix,show_contacts,created_at,last_used_at,revoked_at")
		q.Set("key_hash", "eq."+hashAPIKey(token))
		q.Set("revoked_at", "is.null")
		q.Set("limit", "1")
		var rows []apiKeyRow
		if err := s.db.Select(ctx, "nw_api_keys", q, &rows); err != nil {
			s.writeUpstreamError(w, err)
			return
		}
		if len(rows) == 0 {
			writeError(w, http.StatusUnauthorized, "this key is not valid or was revoked")
			return
		}
		key := rows[0]
		if key.LastUsedAt == nil || time.Since(*key.LastUsedAt) > 5*time.Minute {
			now := time.Now().UTC().Format(time.RFC3339)
			go func() {
				c, cc := context.WithTimeout(context.Background(), 5*time.Second)
				defer cc()
				_ = s.db.Update(c, "nw_api_keys", url.Values{"id": {"eq." + strconv.FormatInt(key.ID, 10)}}, map[string]any{"last_used_at": now}, nil)
			}()
		}
		next(w, r, key)
	}
	return s.limit.limit("external-"+name, 120, time.Minute, inner)
}

// --- masking -------------------------------------------------------------

func maskPhone(p string) string {
	digits := strings.TrimPrefix(p, "+")
	if len(digits) <= 4 {
		return "****"
	}
	return "+" + strings.Repeat("*", len(digits)-4) + digits[len(digits)-4:]
}

func maskEmail(e string) string {
	at := strings.Index(e, "@")
	if at <= 0 {
		return "***"
	}
	return e[:1] + "***" + e[at:]
}

func maskedStr(p *string) *string {
	if p == nil || *p == "" {
		return p
	}
	v := "(hidden)"
	return &v
}

func maskOrder(o *Order) {
	o.PhoneE164 = maskPhone(o.PhoneE164)
	o.AddressLine1 = maskedStr(o.AddressLine1)
	o.AddressLine2 = maskedStr(o.AddressLine2)
	o.Landmark = maskedStr(o.Landmark)
}

// externalOrder is the order shape served to Instinct. Payment gateway refs
// and internal notes are never included.
type externalOrder struct {
	Code          string      `json:"code"`
	Status        string      `json:"status"`
	PaymentStatus string      `json:"payment_status"`
	Channel       string      `json:"channel"`
	CustomerName  string      `json:"customer_name"`
	Phone         string      `json:"phone"`
	SubtotalINR   float64     `json:"subtotal_inr"`
	DiscountINR   float64     `json:"discount_inr"`
	ShippingINR   float64     `json:"shipping_inr"`
	TotalINR      float64     `json:"total_inr"`
	AddressLine1  *string     `json:"address_line1"`
	AddressLine2  *string     `json:"address_line2"`
	City          *string     `json:"city"`
	Pincode       *string     `json:"pincode"`
	Landmark      *string     `json:"landmark"`
	DeliveryNote  *string     `json:"delivery_note"`
	CreatedAt     time.Time   `json:"created_at"`
	Items         []OrderItem `json:"items"`
}

func toExternalOrder(o Order, showContacts bool) externalOrder {
	if !showContacts {
		maskOrder(&o)
	}
	items := o.Items
	for i := range items {
		items[i].ID, items[i].OrderID, items[i].ProductID = 0, 0, nil
	}
	if items == nil {
		items = []OrderItem{}
	}
	return externalOrder{
		Code: o.Code, Status: o.Status, PaymentStatus: o.PaymentStatus, Channel: o.Channel,
		CustomerName: o.CustomerName, Phone: o.PhoneE164,
		SubtotalINR: o.SubtotalINR, DiscountINR: o.DiscountINR, ShippingINR: o.ShippingINR, TotalINR: o.TotalINR,
		AddressLine1: o.AddressLine1, AddressLine2: o.AddressLine2, City: o.City, Pincode: o.Pincode,
		Landmark: o.Landmark, DeliveryNote: o.DeliveryNote, CreatedAt: o.CreatedAt, Items: items,
	}
}

// --- handlers ------------------------------------------------------------

func (s *Server) handleExternalContract(w http.ResponseWriter, r *http.Request, key apiKeyRow) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name":             "NuttyWonders external API",
		"version":          "v1",
		"access":           "read-only",
		"auth":             "Authorization: Bearer <key>. Keys are shown once and can be revoked by the owner.",
		"contacts_visible": key.ShowContacts,
		"rules": []string{
			"Read only. This API cannot create, change, cancel or refund anything.",
			"Never guess. If a value is missing say so. Amounts are in INR.",
			"Customer phone numbers, emails and street addresses are masked unless contacts_visible is true.",
			"Do not share one customer's details with another customer or in public places.",
			"Order status values: new, confirmed, packed, shipped, delivered, cancelled. Payment status values: pending, paid, cod, failed, refunded.",
			"Revenue counts orders that are not cancelled. paid_revenue_inr counts only orders with payment_status paid.",
			"Times are UTC ISO-8601. The shop works in India (IST, UTC+5:30).",
			"Limit is 200 rows per call (default 50). Rate limit 120 requests per minute.",
		},
		"endpoints": map[string]string{
			"GET /api/external/v1/contract":      "this document",
			"GET /api/external/v1/summary":       "order counts by status, today / last 7 days / last 30 days orders and revenue, low stock",
			"GET /api/external/v1/orders":        "list orders. Params: status, payment_status, since, until (RFC3339 or YYYY-MM-DD), q (code or name), limit",
			"GET /api/external/v1/orders/{code}": "one order with items",
			"GET /api/external/v1/products":      "products with price, stock_packs, is_active. Param: active=true|false",
			"GET /api/external/v1/customers":     "customers, newest first. Param: limit",
			"GET /api/external/v1/conversations": "recent WhatsApp messages with customers. Params: limit, phone (only when contacts are visible)",
		},
	})
}

func limitParam(r *http.Request, def, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n < 1 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// parseWhen accepts RFC3339 or YYYY-MM-DD (IST day start).
func parseWhen(v string) (string, bool) {
	if v == "" {
		return "", false
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.UTC().Format(time.RFC3339), true
	}
	ist := time.FixedZone("IST", 5*3600+1800)
	if t, err := time.ParseInLocation("2006-01-02", v, ist); err == nil {
		return t.UTC().Format(time.RFC3339), true
	}
	return "", false
}

func (s *Server) handleExternalOrders(w http.ResponseWriter, r *http.Request, key apiKeyRow) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("select", orderSelect)
	q.Set("order", "created_at.desc")
	q.Set("limit", strconv.Itoa(limitParam(r, 50, 200)))
	in := r.URL.Query()
	if v := in.Get("status"); v != "" && v != "all" {
		if !validOrderStatuses[v] {
			writeError(w, http.StatusBadRequest, "unknown status")
			return
		}
		q.Set("status", "eq."+v)
	}
	if v := in.Get("payment_status"); v != "" && v != "all" {
		if !validPaymentStatuses[v] {
			writeError(w, http.StatusBadRequest, "unknown payment_status")
			return
		}
		q.Set("payment_status", "eq."+v)
	}
	var conds []string
	if v, ok := parseWhen(in.Get("since")); ok {
		conds = append(conds, "created_at.gte."+v)
	} else if in.Get("since") != "" {
		writeError(w, http.StatusBadRequest, "since must be RFC3339 or YYYY-MM-DD")
		return
	}
	if v, ok := parseWhen(in.Get("until")); ok {
		conds = append(conds, "created_at.lt."+v)
	} else if in.Get("until") != "" {
		writeError(w, http.StatusBadRequest, "until must be RFC3339 or YYYY-MM-DD")
		return
	}
	if len(conds) > 0 {
		q.Set("and", "("+strings.Join(conds, ",")+")")
	}
	if search := strings.TrimSpace(in.Get("q")); search != "" {
		like := "ilike.*" + escapePostgrestPattern(search) + "*"
		q.Set("or", "(code."+like+",customer_name."+like+")")
	}
	var orders []Order
	if err := s.db.Select(ctx, "orders", q, &orders); err != nil {
		s.writeUpstreamError(w, err)
		return
	}
	if err := s.loadOrderItems(ctx, orders); err != nil {
		s.writeUpstreamError(w, err)
		return
	}
	out := make([]externalOrder, 0, len(orders))
	for _, o := range orders {
		out = append(out, toExternalOrder(o, key.ShowContacts))
	}
	writeJSON(w, http.StatusOK, map[string]any{"orders": out, "count": len(out), "contacts_visible": key.ShowContacts})
}

func (s *Server) handleExternalOrder(w http.ResponseWriter, r *http.Request, key apiKeyRow) {
	code := strings.ToUpper(strings.TrimSpace(r.PathValue("code")))
	if code == "" || len(code) > 40 {
		writeError(w, http.StatusBadRequest, "order code required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	orders, err := s.queryOrders(ctx, url.Values{"code": {"eq." + code}, "limit": {"1"}})
	if err != nil {
		s.writeUpstreamError(w, err)
		return
	}
	if len(orders) == 0 {
		writeError(w, http.StatusNotFound, "order not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"order": toExternalOrder(orders[0], key.ShowContacts), "contacts_visible": key.ShowContacts})
}

type externalProduct struct {
	Slug          string   `json:"slug"`
	Name          string   `json:"name"`
	Category      string   `json:"category"`
	PackSizeG     int      `json:"pack_size_g"`
	PriceINR      float64  `json:"price_inr"`
	StockPacks    int      `json:"stock_packs"`
	IsActive      bool     `json:"is_active"`
	ShelfLifeDays int      `json:"shelf_life_days"`
	Ingredients   []string `json:"ingredients"`
	Allergens     []string `json:"allergens"`
}

func (s *Server) loadProducts(ctx context.Context, active string) ([]externalProduct, error) {
	q := url.Values{}
	q.Set("select", "slug,name,category,pack_size_g,price_inr,stock_packs,is_active,shelf_life_days,ingredients,allergens,sort_order")
	q.Set("order", "sort_order.asc,id.asc")
	switch active {
	case "true":
		q.Set("is_active", "eq.true")
	case "false":
		q.Set("is_active", "eq.false")
	}
	var rows []externalProduct
	err := s.db.Select(ctx, "products", q, &rows)
	if rows == nil {
		rows = []externalProduct{}
	}
	return rows, err
}

func (s *Server) handleExternalProducts(w http.ResponseWriter, r *http.Request, _ apiKeyRow) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	rows, err := s.loadProducts(ctx, r.URL.Query().Get("active"))
	if err != nil {
		s.writeUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"products": rows, "count": len(rows)})
}

func (s *Server) handleExternalCustomers(w http.ResponseWriter, r *http.Request, key apiKeyRow) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("select", "id,phone_e164,name,email,city,pincode,marketing_opt_in,unsubscribed,support_mode,assigned_to,created_at")
	q.Set("order", "created_at.desc")
	q.Set("limit", strconv.Itoa(limitParam(r, 50, 200)))
	var rows []Customer
	if err := s.db.Select(ctx, "customers", q, &rows); err != nil {
		s.writeUpstreamError(w, err)
		return
	}
	type outCustomer struct {
		Name      *string   `json:"name"`
		Phone     string    `json:"phone"`
		Email     *string   `json:"email"`
		City      *string   `json:"city"`
		Pincode   *string   `json:"pincode"`
		CreatedAt time.Time `json:"created_at"`
	}
	out := make([]outCustomer, 0, len(rows))
	for _, c := range rows {
		phone := c.PhoneE164
		email := c.Email
		if !key.ShowContacts {
			phone = maskPhone(phone)
			if email != nil && *email != "" {
				m := maskEmail(*email)
				email = &m
			}
		}
		out = append(out, outCustomer{c.Name, phone, email, c.City, c.Pincode, c.CreatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"customers": out, "count": len(out), "contacts_visible": key.ShowContacts})
}

func (s *Server) handleExternalConversations(w http.ResponseWriter, r *http.Request, key apiKeyRow) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("select", "id,direction,phone_e164,body,status,order_id,created_at,message_type")
	q.Set("order", "created_at.desc")
	q.Set("limit", strconv.Itoa(limitParam(r, 50, 200)))
	if p := strings.TrimSpace(r.URL.Query().Get("phone")); p != "" {
		if !key.ShowContacts {
			writeError(w, http.StatusForbidden, "filtering by phone needs a key with contacts visible")
			return
		}
		q.Set("phone_e164", "eq."+p)
	}
	var rows []WhatsAppMessage
	if err := s.db.Select(ctx, "whatsapp_messages", q, &rows); err != nil {
		s.writeUpstreamError(w, err)
		return
	}
	type outMsg struct {
		Direction string    `json:"direction"`
		Phone     string    `json:"phone"`
		Body      *string   `json:"body"`
		Type      string    `json:"message_type"`
		CreatedAt time.Time `json:"created_at"`
	}
	out := make([]outMsg, 0, len(rows))
	for _, m := range rows {
		phone := m.PhoneE164
		if !key.ShowContacts {
			phone = maskPhone(phone)
		}
		out = append(out, outMsg{m.Direction, phone, m.Body, m.MessageType, m.CreatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": out, "count": len(out), "contacts_visible": key.ShowContacts})
}

func (s *Server) handleExternalSummary(w http.ResponseWriter, r *http.Request, _ apiKeyRow) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	ist := time.FixedZone("IST", 5*3600+1800)
	now := time.Now().In(ist)
	startToday := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, ist)
	since30 := startToday.AddDate(0, 0, -29)

	q := url.Values{}
	q.Set("select", "status,payment_status,total_inr,created_at")
	q.Set("created_at", "gte."+since30.UTC().Format(time.RFC3339))
	q.Set("order", "created_at.desc")
	q.Set("limit", "5000")
	var rows []Order
	if err := s.db.Select(ctx, "orders", q, &rows); err != nil {
		s.writeUpstreamError(w, err)
		return
	}
	type window struct {
		Orders         int     `json:"orders"`
		RevenueINR     float64 `json:"revenue_inr"`
		PaidRevenueINR float64 `json:"paid_revenue_inr"`
	}
	var today, last7, last30 window
	byStatus := map[string]int{}
	start7 := startToday.AddDate(0, 0, -6)
	for _, o := range rows {
		byStatus[o.Status]++
		if o.Status == "cancelled" {
			continue
		}
		add := func(w *window) {
			w.Orders++
			w.RevenueINR += o.TotalINR
			if o.PaymentStatus == "paid" {
				w.PaidRevenueINR += o.TotalINR
			}
		}
		add(&last30)
		if !o.CreatedAt.Before(start7) {
			add(&last7)
		}
		if !o.CreatedAt.Before(startToday) {
			add(&today)
		}
	}
	products, err := s.loadProducts(ctx, "true")
	if err != nil {
		s.writeUpstreamError(w, err)
		return
	}
	low := []map[string]any{}
	sort.Slice(products, func(i, j int) bool { return products[i].StockPacks < products[j].StockPacks })
	for _, p := range products {
		if p.StockPacks <= 5 {
			low = append(low, map[string]any{"name": p.Name, "slug": p.Slug, "stock_packs": p.StockPacks})
		}
	}
	truncated := len(rows) >= 5000
	writeJSON(w, http.StatusOK, map[string]any{
		"as_of":                  now.Format(time.RFC3339),
		"timezone":               "Asia/Kolkata",
		"today":                  today,
		"last_7_days":            last7,
		"last_30_days":           last30,
		"orders_by_status_30d":   byStatus,
		"low_stock_active_items": low,
		"low_stock_threshold":    5,
		"truncated":              truncated,
		"note":                   "revenue excludes cancelled orders; paid_revenue_inr counts only payment_status=paid",
	})
}

// --- owner-only key management (Studio login) ------------------------------

func (s *Server) handleAdminCreateAPIKey(w http.ResponseWriter, r *http.Request, _ adminIdentity) {
	var req struct {
		Name         string `json:"name"`
		ShowContacts bool   `json:"show_contacts"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 80 {
		writeError(w, http.StatusBadRequest, "give the key a short name")
		return
	}
	key, err := newAPIKey()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create a key")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	row := map[string]any{"name": req.Name, "key_hash": hashAPIKey(key), "key_prefix": key[:len(externalPrefix)+4], "show_contacts": req.ShowContacts}
	if err := s.db.Insert(ctx, "nw_api_keys", row, nil); err != nil {
		s.writeUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"key": key, "name": req.Name, "show_contacts": req.ShowContacts, "note": "Save this key now. It cannot be shown again."})
}

func (s *Server) handleAdminListAPIKeys(w http.ResponseWriter, r *http.Request, _ adminIdentity) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("select", "id,name,key_prefix,show_contacts,created_at,last_used_at,revoked_at")
	q.Set("order", "created_at.desc")
	var rows []apiKeyRow
	if err := s.db.Select(ctx, "nw_api_keys", q, &rows); err != nil {
		s.writeUpstreamError(w, err)
		return
	}
	if rows == nil {
		rows = []apiKeyRow{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": rows})
}

func (s *Server) handleAdminRevokeAPIKey(w http.ResponseWriter, r *http.Request, _ adminIdentity) {
	id, err := pathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	body := map[string]any{"revoked_at": time.Now().UTC().Format(time.RFC3339)}
	if err := s.db.Update(ctx, "nw_api_keys", url.Values{"id": {"eq." + strconv.FormatInt(id, 10)}}, body, nil); err != nil {
		s.writeUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true})
}
