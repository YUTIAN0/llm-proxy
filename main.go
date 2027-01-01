package main

import (
	"context"
	"crypto/subtle"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/metrics"
	"github.com/llm-proxy/proxy"
	"github.com/llm-proxy/relay"
	"github.com/llm-proxy/service"
	"github.com/llm-proxy/storage"
)

type configStore struct {
	mu   sync.RWMutex
	cfg  *config.Config
	path string
}

func (s *configStore) get() *config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func (s *configStore) set(cfg *config.Config) {
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
}

func main() {
	configPath := flag.String("config", "config.yaml", "path to config file")
	importAudit := flag.String("import-audit", "", "import a JSONL audit file into configured storage and exit")
	flag.Parse()

	store := &configStore{path: *configPath}
	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}
	if *importAudit != "" {
		if err := importAuditFileFromConfig(cfg, *importAudit); err != nil {
			log.Fatalf("failed to import audit file: %v", err)
		}
		return
	}
	if err := applyConfig(cfg, store.get()); err != nil {
		log.Fatalf("failed to apply config: %v", err)
	}
	store.set(cfg)

	persist, err := initPersistence(cfg)
	if err != nil {
		log.Fatalf("failed to initialize storage: %v", err)
	}
	if persist != nil {
		defer func() {
			if err := persist.close(); err != nil {
				log.Printf("failed to close storage: %v", err)
			}
		}()
	}

	var ready atomic.Bool
	ready.Store(true)
	router := buildRouter(store, &ready, persist)

	addr := ":8080"
	if cfg.Server.Port > 0 {
		addr = fmt.Sprintf(":%d", cfg.Server.Port)
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           router,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		log.Printf("starting server on %s", addr)
		if cfg.Server.TLS.Cert != "" && cfg.Server.TLS.Key != "" {
			serverErr <- srv.ListenAndServeTLS(cfg.Server.TLS.Cert, cfg.Server.TLS.Key)
		} else {
			serverErr <- srv.ListenAndServe()
		}
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	lastStat := fileStat(*configPath)
	var watchTicker *time.Ticker
	var watchCh <-chan time.Time
	if watchEnabled(cfg) {
		watchTicker = time.NewTicker(watchInterval(cfg))
		watchCh = watchTicker.C
		defer watchTicker.Stop()
	}

	for {
		select {
		case err := <-serverErr:
			if err != nil && err != http.ErrServerClosed {
				log.Printf("server error: %v", err)
			}
			shutdownServer(srv, store, &ready)
			return
		case sig := <-sigCh:
			if sig == syscall.SIGHUP {
				lastStat = reloadConfig(store, lastStat)
				if watchTicker != nil {
					watchTicker.Reset(watchInterval(store.get()))
				}
				continue
			}
			log.Printf("received signal %v, shutting down", sig)
			shutdownServer(srv, store, &ready)
			return
		case <-watchCh:
			stat := fileStat(*configPath)
			if stat.changed(lastStat) {
				lastStat = reloadConfig(store, lastStat)
				if watchTicker != nil {
					next := store.get()
					if watchEnabled(next) {
						watchTicker.Reset(watchInterval(next))
					} else {
						watchTicker.Stop()
						watchCh = nil
					}
				}
			}
		}
	}
}

type fileMeta struct {
	modTime time.Time
	size    int64
	exists  bool
}

func fileStat(path string) fileMeta {
	info, err := os.Stat(path)
	if err != nil {
		return fileMeta{}
	}
	return fileMeta{modTime: info.ModTime(), size: info.Size(), exists: true}
}

func (m fileMeta) changed(old fileMeta) bool {
	if !m.exists {
		return false
	}
	return m.modTime != old.modTime || m.size != old.size || !old.exists
}

func watchEnabled(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	if cfg.Server.WatchConfig == nil {
		return true
	}
	return *cfg.Server.WatchConfig
}

func watchInterval(cfg *config.Config) time.Duration {
	if cfg != nil && cfg.Server.WatchInterval != "" {
		if d, err := time.ParseDuration(cfg.Server.WatchInterval); err == nil && d > 0 {
			return d
		}
	}
	return 5 * time.Second
}

func reloadConfig(store *configStore, oldStat fileMeta) fileMeta {
	cfg, err := config.Load(store.path)
	if err != nil {
		log.Printf("config reload failed, keeping previous config: %v", err)
		logger.Error("config reload failed", logger.Fields{"code": logger.CodeConfigInvalid, "error": err.Error()})
		metrics.RecordConfigReload(false)
		return oldStat
	}
	oldCfg := store.get()
	if err := applyConfig(cfg, oldCfg); err != nil {
		log.Printf("config reload failed while applying, keeping previous state where possible: %v", err)
		logger.Error("config apply failed", logger.Fields{"code": logger.CodeConfigInvalid, "error": err.Error()})
		metrics.RecordConfigReload(false)
		return oldStat
	}
	store.set(cfg)
	if oldCfg != nil {
		if cfg.Server.Port != oldCfg.Server.Port || cfg.Server.TLS != oldCfg.Server.TLS {
			log.Printf("warning: server.port/tls changed; restart required to rebind listener")
		}
		if !reflect.DeepEqual(cfg.Storage, oldCfg.Storage) {
			log.Printf("warning: storage configuration changed; restart required to apply")
		}
	}
	log.Printf("configuration reloaded from %s", store.path)
	logger.Info("configuration reloaded", logger.Fields{"path": store.path})
	metrics.RecordConfigReload(true)
	return fileStat(store.path)
}

// applyConfig applies a validated configuration to all runtime components.
func applyConfig(cfg *config.Config, oldCfg *config.Config) error {
	if cfg == nil {
		return fmt.Errorf("nil config")
	}
	if err := logger.Init(logger.Config{
		Level:     cfg.Log.Level,
		File:      cfg.Log.File,
		MaxSize:   cfg.Log.MaxSize,
		MaxFiles:  cfg.Log.MaxFiles,
		AuditFile: cfg.Log.AuditFile,
		Format:    cfg.Log.Format,
	}); err != nil {
		return fmt.Errorf("init logger: %w", err)
	}
	channel.Init(cfg)
	channel.InitStats(cfg.Stats)
	service.InitTokenEncoders()
	relay.SetConfig(cfg)
	channel.InitHealthChecker(cfg.HealthCheck, channel.GetAllChannels())

	proxy.Init(cfg.Proxy)
	verifySSL := true
	if cfg.Server.VerifySSL != nil {
		verifySSL = *cfg.Server.VerifySSL
	}
	proxy.SetVerifySSL(verifySSL)
	if !verifySSL {
		log.Printf("warning: upstream TLS certificate verification is disabled")
	}
	_ = oldCfg
	return nil
}

func shutdownServer(srv *http.Server, store *configStore, ready *atomic.Bool) {
	ready.Store(false)
	cfg := store.get()
	timeout := 30 * time.Second
	if cfg != nil && cfg.Server.ShutdownTimeout != "" {
		if d, err := time.ParseDuration(cfg.Server.ShutdownTimeout); err == nil && d > 0 {
			timeout = d
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("graceful shutdown timed out or failed: %v", err)
		_ = srv.Close()
	}
	channel.StopHealthChecker()
	channel.StopStats()
	relay.CloseResponseCache()
	proxy.CloseIdleConnections()
	log.Printf("server stopped")
}

func buildRouter(store *configStore, ready *atomic.Bool, persist *persistenceHandle) *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())

	// OpenAI compatible and Claude/Gemini relay handlers
	r.POST("/v1/*path", relay.RelayHandler)
	r.POST("/v1beta/*path", relay.RelayHandler)

	// GET /v1/models and GET /v1/models/:model
	r.GET("/v1/*path", func(c *gin.Context) {
		cfg := store.get()
		fullPath := c.Param("path")
		clientAPIKey := extractAPIKey(c)
		if cfg != nil && (cfg.RequireValidKey || clientAPIKey != "") && !channel.IsKeyRecognized(clientAPIKey) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid API key"})
			return
		}

		// GET /v1/models - list models
		if fullPath == "/models" || fullPath == "/models/" {
			models := channel.GetAllChannelModels()
			if clientAPIKey != "" {
				ak, ok := channel.ValidateAPIKey(clientAPIKey)
				if ok {
					models = channel.GetAllowedModelsWithAliases(ak)
				}
			}
			data := make([]map[string]any, 0, len(models))
			for _, m := range models {
				data = append(data, map[string]any{"id": m, "object": "model"})
			}
			c.JSON(http.StatusOK, gin.H{"object": "list", "data": data})
			return
		}

		// GET /v1/models/:model - get single model info
		if strings.HasPrefix(fullPath, "/models/") {
			modelName := strings.TrimPrefix(fullPath, "/models/")
			if modelName != "" {
				if ak, ok := channel.ValidateAPIKey(clientAPIKey); ok {
					if err := channel.CheckAPIKeyModelPermission(ak, modelName); err != nil {
						c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
						return
					}
				}
				resolved := channel.ResolveModelAlias(modelName)
				result := gin.H{
					"id":       modelName,
					"object":   "model",
					"owned_by": "llm-proxy",
				}
				if resolved != modelName {
					result["alias_for"] = resolved
				}
				c.JSON(http.StatusOK, result)
				return
			}
		}

		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	// GET /v1beta/models - Gemini-style model list
	r.GET("/v1beta/*path", func(c *gin.Context) {
		cfg := store.get()
		fullPath := c.Param("path")
		clientAPIKey := extractAPIKey(c)
		if cfg != nil && (cfg.RequireValidKey || clientAPIKey != "") && !channel.IsKeyRecognized(clientAPIKey) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid API key"})
			return
		}

		if fullPath == "/models" || fullPath == "/models/" {
			models := channel.GetAllChannelModels()
			if clientAPIKey != "" {
				ak, ok := channel.ValidateAPIKey(clientAPIKey)
				if ok {
					models = channel.GetAllowedModelsWithAliases(ak)
				}
			}
			modelsList := make([]map[string]any, 0, len(models))
			for _, m := range models {
				modelsList = append(modelsList, map[string]any{
					"name":         fmt.Sprintf("models/%s", m),
					"display_name": m,
				})
			}
			c.JSON(http.StatusOK, gin.H{"models": modelsList})
			return
		}

		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	// Liveness and readiness probes
	r.GET("/livez", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "alive"})
	})
	r.GET("/readyz", func(c *gin.Context) {
		if ready == nil || !ready.Load() || store.get() == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "not ready"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ready"})
	})

	// Prometheus metrics endpoint
	r.GET("/metrics", gin.WrapH(metrics.Handler()))

	// GET /health/channels - channel health status (admin only when admin_key is set)
	r.GET("/health/channels", func(c *gin.Context) {
		cfg := store.get()
		if !isAdminAuthorized(c, adminKey(cfg)) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		health := channel.GetAllHealth()
		c.JSON(http.StatusOK, gin.H{"channels": health})
	})

	// GET /admin/stats - live runtime statistics
	r.GET("/admin/stats", func(c *gin.Context) {
		cfg := store.get()
		if !isAdminAuthorized(c, adminKey(cfg)) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		c.JSON(http.StatusOK, buildAdminStats(c.Request.Context(), cfg, persist))
	})

	// GET /admin/config - redacted running configuration
	r.GET("/admin/config", func(c *gin.Context) {
		cfg := store.get()
		if !isAdminAuthorized(c, adminKey(cfg)) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		adminConfigGet(c, cfg)
	})

	// POST /admin/config/validate - validate a candidate configuration without applying it
	r.POST("/admin/config/validate", func(c *gin.Context) {
		cfg := store.get()
		if !isAdminAuthorized(c, adminKey(cfg)) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		adminConfigValidate(c)
	})

	// GET /admin/cache/stats - response cache, prompt cache and key pool statistics
	r.GET("/admin/cache/stats", func(c *gin.Context) {
		cfg := store.get()
		if !isAdminAuthorized(c, adminKey(cfg)) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		adminCacheStats(c, cfg, persist)
	})

	// GET /admin/errors - query failed requests from the audit log
	r.GET("/admin/errors", func(c *gin.Context) {
		cfg := store.get()
		if !isAdminAuthorized(c, adminKey(cfg)) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		queryAuditErrors(c, cfg, persist)
	})

	// GET /usage - usage report (JSON or text)
	r.GET("/usage", func(c *gin.Context) {
		cfg := store.get()
		if !isAdminAuthorized(c, adminKey(cfg)) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		var entries []logger.AuditEntry
		if st := storeFrom(persist); st != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
			var err error
			entries, _, err = st.QueryAudits(ctx, storage.AuditFilter{})
			cancel()
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
		} else {
			if cfg == nil || cfg.Log.AuditFile == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "audit_file not configured"})
				return
			}
			var err error
			entries, err = loadAuditEntriesCached(cfg.Log.AuditFile)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
		}
		report := logger.GenerateReport(entries)
		format := c.Query("format")
		if format == "json" {
			jsonBytes, _ := logger.FormatReportJSON(report)
			c.Data(http.StatusOK, "application/json", jsonBytes)
		} else {
			text := logger.FormatReport(report)
			c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(text))
		}
	})

	// GET /usage/{key} - usage stats for a specific API key
	r.GET("/usage/:key", func(c *gin.Context) {
		cfg := store.get()
		if !isAdminAuthorized(c, adminKey(cfg)) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		keyName := c.Param("key")
		var entries []logger.AuditEntry
		if st := storeFrom(persist); st != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
			var err error
			entries, _, err = st.QueryAudits(ctx, storage.AuditFilter{APIKeyName: keyName})
			cancel()
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
		} else {
			if cfg == nil || cfg.Log.AuditFile == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "audit_file not configured"})
				return
			}
			loaded, err := loadAuditEntriesCached(cfg.Log.AuditFile)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			for _, e := range loaded {
				if e.APIKeyName == keyName {
					entries = append(entries, e)
				}
			}
		}
		report := logger.GenerateReport(entries)
		format := c.Query("format")
		if format == "json" {
			jsonBytes, _ := logger.FormatReportJSON(report)
			c.Data(http.StatusOK, "application/json", jsonBytes)
		} else {
			text := logger.FormatReport(report)
			c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(text))
		}
	})

	return r
}

func adminKey(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.Server.AdminKey
}

func buildAdminStats(ctx context.Context, cfg *config.Config, persist *persistenceHandle) gin.H {
	cfgSummary := gin.H{}
	var keys []map[string]any
	if cfg != nil {
		var channels []map[string]any
		for _, ch := range cfg.Channels {
			channels = append(channels, map[string]any{
				"name":           ch.Name,
				"format":         ch.Format,
				"models":         ch.Models,
				"weight":         ch.Weight,
				"priority":       ch.Priority,
				"max_concurrent": ch.MaxConcurrent,
			})
		}
		cfgSummary["channels"] = channels
		cfgSummary["default_channel"] = cfg.DefaultChannel
		cfgSummary["routing_strategy"] = cfg.Routing.Strategy
		cfgSummary["retry"] = cfg.Retry
		cfgSummary["api_keys"] = len(cfg.APIKeys)
		for _, ak := range cfg.APIKeys {
			keys = append(keys, channel.APIKeyQuotaStatus(ak.Key, &ak))
		}
	}
	statsSnapshot := channel.StatsSnapshot()
	if st := storeFrom(persist); st != nil && cfg != nil && cfg.Stats.Enabled {
		queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		snap, err := st.StatsSnapshot(queryCtx, int64(time.Since(processStart).Seconds()))
		cancel()
		if err != nil {
			log.Printf("[storage] stats snapshot failed: %v", err)
		} else {
			statsSnapshot = snap
		}
	}
	return gin.H{
		"metrics":          metrics.GetSnapshot(),
		"channels":         cfgSummary["channels"],
		"default_channel":  cfgSummary["default_channel"],
		"routing_strategy": cfgSummary["routing_strategy"],
		"retry":            cfgSummary["retry"],
		"health":           channel.GetAllHealth(),
		"circuit_breakers": relay.GetCircuitBreakers(),
		"concurrency":      channel.ChannelConcurrencySnapshot(),
		"stats":            statsSnapshot,
		"api_key_quotas":   keys,
		"response_cache":   relay.ResponseCacheSnapshot(ctx),
		"prompt_cache":     buildPromptCacheStats(cfg, statsSnapshot),
		"key_pools":        channel.ChannelKeyPoolSnapshot(),
		"header_policy": gin.H{
			"enabled": cfg != nil && cfg.HeaderPolicy.Enabled,
			"rules":   headerPolicyRuleCount(cfg),
		},
	}
}

func buildPromptCacheStats(cfg *config.Config, statsSnapshot map[string]any) gin.H {
	resolved := config.PromptCacheConfig{}.Resolved()
	if cfg != nil {
		resolved = cfg.PromptCache.Resolved()
	}
	out := gin.H{
		"enabled":         resolved.Enabled,
		"ttl":             resolved.TTL,
		"max_breakpoints": resolved.MaxBreakpoints,
		"inject_system":   resolved.InjectSystem,
		"inject_tools":    resolved.InjectTools,
		"inject_messages": resolved.InjectMessages,
	}
	var inputTokens, cacheRead, cacheCreate5m, cacheCreate1h int64
	if statsSnapshot != nil {
		if keys, ok := statsSnapshot["keys"].([]map[string]any); ok {
			for _, k := range keys {
				inputTokens += anyInt64(k["input_tokens"])
				cacheRead += anyInt64(k["cache_read_tokens"])
				cacheCreate5m += anyInt64(k["cache_creation_5m_tokens"])
				cacheCreate1h += anyInt64(k["cache_creation_1h_tokens"])
			}
		}
	}
	hitRate := 0.0
	if inputTokens > 0 && cacheRead > 0 {
		hitRate = float64(cacheRead) / float64(inputTokens)
	}
	out["cache_read_tokens"] = cacheRead
	out["cache_creation_tokens"] = cacheCreate5m + cacheCreate1h
	out["cache_creation_5m_tokens"] = cacheCreate5m
	out["cache_creation_1h_tokens"] = cacheCreate1h
	out["cache_hit_rate"] = hitRate
	return out
}

func headerPolicyRuleCount(cfg *config.Config) int {
	if cfg == nil {
		return 0
	}
	return len(cfg.HeaderPolicy.Rules)
}

func anyInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case float64:
		return int64(n)
	default:
		return 0
	}
}

func queryAuditErrors(c *gin.Context, cfg *config.Config, persist *persistenceHandle) {
	channelFilter := c.Query("channel")
	modelFilter := c.Query("model")
	keyFilter := c.Query("key")
	endpointFilter := c.Query("endpoint")
	formatFilter := c.Query("format")
	var since time.Time
	if sinceStr := c.Query("since"); sinceStr != "" {
		if t, err := time.Parse(time.RFC3339, sinceStr); err == nil {
			since = t
		} else if d, err := time.ParseDuration(sinceStr); err == nil && d > 0 {
			since = time.Now().Add(-d)
		}
	}
	minStatus := 400
	statusQuery := c.Query("min_status")
	if statusQuery == "" {
		statusQuery = c.Query("status")
	}
	if statusQuery != "" {
		if n, err := strconv.Atoi(statusQuery); err == nil && n >= 0 {
			minStatus = n
		}
	}
	limit := 100
	if s := c.Query("limit"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	offset := 0
	if s := c.Query("offset"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			offset = n
		}
	}
	if st := storeFrom(persist); st != nil {
		filter := storage.AuditFilter{
			MinStatus:  minStatus,
			Channel:    channelFilter,
			Model:      modelFilter,
			APIKeyName: keyFilter,
			Endpoint:   endpointFilter,
			Format:     formatFilter,
			Limit:      limit,
			Offset:     offset,
			OrderDesc:  true,
		}
		if !since.IsZero() {
			filter.Since = &since
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
		entries, total, err := st.QueryAudits(ctx, filter)
		cancel()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if offset > total {
			offset = total
		}
		if entries == nil {
			entries = []logger.AuditEntry{}
		}
		c.JSON(http.StatusOK, gin.H{
			"total":  total,
			"limit":  limit,
			"offset": offset,
			"errors": entries,
		})
		return
	}
	if cfg == nil || cfg.Log.AuditFile == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "audit_file not configured"})
		return
	}
	entries, err := loadAuditEntriesCached(cfg.Log.AuditFile)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	var filtered []logger.AuditEntry
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.StatusCode < minStatus {
			continue
		}
		if channelFilter != "" && e.ChannelName != channelFilter {
			continue
		}
		if modelFilter != "" && e.Model != modelFilter {
			continue
		}
		if keyFilter != "" && e.APIKeyName != keyFilter {
			continue
		}
		if endpointFilter != "" && e.Endpoint != endpointFilter && relay.EndpointLabel(e.Endpoint) != endpointFilter {
			continue
		}
		if formatFilter != "" && e.Format != formatFilter && e.UpstreamFormat != formatFilter {
			continue
		}
		if !since.IsZero() {
			t, err := time.Parse(time.RFC3339, e.Timestamp)
			if err != nil || t.Before(since) {
				continue
			}
		}
		filtered = append(filtered, e)
	}
	total := len(filtered)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := filtered[offset:end]
	if page == nil {
		page = []logger.AuditEntry{}
	}
	c.JSON(http.StatusOK, gin.H{
		"total":  total,
		"limit":  limit,
		"offset": offset,
		"errors": page,
	})
}

func extractAPIKey(c *gin.Context) string {
	key := c.GetHeader("X-API-Key")
	if key == "" {
		key = c.GetHeader("x-api-key")
	}
	if key == "" {
		auth := strings.TrimSpace(c.GetHeader("Authorization"))
		if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
			key = strings.TrimSpace(auth[7:])
		}
	}
	if key == "" {
		key = c.GetHeader("X-Goog-Api-Key")
	}
	if key == "" {
		key = c.GetHeader("x-goog-api-key")
	}
	return key
}

// isAdminAuthorized checks the configured admin key using constant-time comparison.
// If adminKey is empty, admin endpoints are open (backward compatible).
func isAdminAuthorized(c *gin.Context, adminKey string) bool {
	if adminKey == "" {
		return true
	}
	key := extractAPIKey(c)
	if key == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(key), []byte(adminKey)) == 1
}

// auditCache caches parsed audit entries keyed by file path, invalidated by
// modification time and size so /usage does not re-read the whole file per request.
var auditCache = struct {
	mu      sync.Mutex
	path    string
	modTime time.Time
	size    int64
	entries []logger.AuditEntry
}{}

func loadAuditEntriesCached(path string) ([]logger.AuditEntry, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	auditCache.mu.Lock()
	defer auditCache.mu.Unlock()
	if auditCache.path == path && auditCache.modTime.Equal(info.ModTime()) && auditCache.size == info.Size() {
		return auditCache.entries, nil
	}
	entries, err := logger.ReadAuditFile(path)
	if err != nil {
		return nil, err
	}
	auditCache.path = path
	auditCache.modTime = info.ModTime()
	auditCache.size = info.Size()
	auditCache.entries = entries
	return entries, nil
}
