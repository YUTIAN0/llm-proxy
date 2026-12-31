package main

import (
	"crypto/subtle"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/proxy"
	"github.com/llm-proxy/relay"
	"github.com/llm-proxy/service"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to config file")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	// Initialize logger
	err = logger.Init(logger.Config{
		Level:     cfg.Log.Level,
		File:      cfg.Log.File,
		MaxSize:   cfg.Log.MaxSize,
		MaxFiles:  cfg.Log.MaxFiles,
		AuditFile: cfg.Log.AuditFile,
		Format:    cfg.Log.Format,
	})
	if err != nil {
		log.Fatalf("failed to init logger: %v", err)
	}

	channel.Init(cfg)
	channel.InitStats(cfg.Stats)
	service.InitTokenEncoders()
	relay.SetConfig(cfg)
	channels := channel.GetAllChannels()
	channel.InitHealthChecker(cfg.HealthCheck, channels)

	// Initialize proxy if configured
	proxy.Init(cfg.Proxy)
	if proxy.IsEnabled() {
		log.Printf("proxy enabled: socks5://%s", cfg.Proxy.Addr)
	}

	// SSL verification setting (default: verify)
	verifySSL := true
	if cfg.Server.VerifySSL != nil {
		verifySSL = *cfg.Server.VerifySSL
	}
	proxy.SetVerifySSL(verifySSL)
	if !verifySSL {
		log.Printf("warning: upstream TLS certificate verification is disabled")
	}

	r := gin.Default()

	// OpenAI compatible and Claude/Gemini relay handlers
	r.POST("/v1/*path", relay.RelayHandler)
	r.POST("/v1beta/*path", relay.RelayHandler)

	// GET /v1/models and GET /v1/models/:model
	r.GET("/v1/*path", func(c *gin.Context) {
		fullPath := c.Param("path")
		clientAPIKey := extractAPIKey(c)
		if (cfg.RequireValidKey || clientAPIKey != "") && !channel.IsKeyRecognized(clientAPIKey) {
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
		fullPath := c.Param("path")
		clientAPIKey := extractAPIKey(c)
		if (cfg.RequireValidKey || clientAPIKey != "") && !channel.IsKeyRecognized(clientAPIKey) {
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

	// GET /health/channels - channel health status (admin only when admin_key is set)
	r.GET("/health/channels", func(c *gin.Context) {
		if !isAdminAuthorized(c, cfg.Server.AdminKey) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		health := channel.GetAllHealth()
		c.JSON(http.StatusOK, gin.H{"channels": health})
	})

	// GET /usage - usage report (JSON or text)
	r.GET("/usage", func(c *gin.Context) {
		if !isAdminAuthorized(c, cfg.Server.AdminKey) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		if cfg.Log.AuditFile == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "audit_file not configured"})
			return
		}
		entries, err := loadAuditEntriesCached(cfg.Log.AuditFile)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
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
		if !isAdminAuthorized(c, cfg.Server.AdminKey) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		keyName := c.Param("key")
		if cfg.Log.AuditFile == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "audit_file not configured"})
			return
		}
		entries, err := loadAuditEntriesCached(cfg.Log.AuditFile)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		// Filter entries by API key
		var filtered []logger.AuditEntry
		for _, e := range entries {
			if e.APIKeyName == keyName {
				filtered = append(filtered, e)
			}
		}
		report := logger.GenerateReport(filtered)
		format := c.Query("format")
		if format == "json" {
			jsonBytes, _ := logger.FormatReportJSON(report)
			c.Data(http.StatusOK, "application/json", jsonBytes)
		} else {
			text := logger.FormatReport(report)
			c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(text))
		}
	})

	addr := ":8080"
	if cfg.Server.Port > 0 {
		addr = fmt.Sprintf(":%d", cfg.Server.Port)
	}

	log.Printf("starting server on %s", addr)
	if cfg.Server.TLS.Cert != "" && cfg.Server.TLS.Key != "" {
		log.Fatal(r.RunTLS(addr, cfg.Server.TLS.Cert, cfg.Server.TLS.Key))
	} else {
		log.Fatal(r.Run(addr))
	}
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
