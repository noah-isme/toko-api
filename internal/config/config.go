package config

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/v2"

	"github.com/noah-isme/backend-toko/internal/events"
)

// Config holds application configuration loaded from the environment.
type Config struct {
	AppEnv                     string
	Port                       string
	DatabaseURL                string
	RedisURL                   string
	RedisCachePrefix           string
	QueueRedisPrefix           string
	DBMaxOpenConns             int
	DBMaxIdleConns             int
	WorkerDBMaxOpenConns       int
	WorkerDBMaxIdleConns       int
	DBConnMaxLifetime          time.Duration
	DBStatementCacheCapacity   int
	HTTPMaxInFlight            int
	JWTSecret                  string
	JWTIssuer                  string
	JWTAudience                string
	JWTClockSkew               time.Duration
	CORSAllowedOrigins         []string
	MidtransServerKey          string
	MidtransClientKey          string
	MidtransBaseURL            string
	XenditSecretKey            string
	XenditCallbackToken        string
	XenditBaseURL              string
	PaymentBankName            string
	PaymentBankAccountName     string
	PaymentBankAccountNumber   string
	PaymentQRURL               string
	PaymentProvider            string
	PaymentSandbox             bool
	PaymentIntentTTL           time.Duration
	PaymentCallbackBaseURL     string
	RajaOngkirAPIKey           string
	RajaOngkirBaseURL          string
	ShippingOriginCode         string
	ShippingTrackReplayTTL     time.Duration
	ShippingProvider           string
	ShippingCallbackBaseURL    string
	ShippingWebhookSecret      string        // X-Webhook-Secret for courier webhooks; unset = accepted only in development
	ShippingDefaultWeightGram  int           // SHIPPING_DEFAULT_WEIGHT_GRAM, default 1000
	ShippingCouriers           []string      // SHIPPING_COURIERS, default "jne"
	ShippingQuoteCacheTTL      time.Duration // SHIPPING_QUOTE_CACHE_TTL, default 15m; 0 disables
	NotifyOnShipped            bool
	NotifyOnOutForDelivery     bool
	NotifyOnDelivered          bool
	AccessTokenTTL             time.Duration
	RefreshTokenTTL            time.Duration
	PasswordResetTTL           time.Duration
	RefreshCookieName          string
	RefreshCookieDomain        string
	RefreshCookieSecure        bool
	RefreshCookieSameSite      http.SameSite
	PublicBaseURL              string
	CatalogDefaultPage         int
	CatalogDefaultLimit        int
	CatalogMaxLimit            int
	CatalogCacheTTL            time.Duration
	CartTTL                    time.Duration
	PricingTaxRateBPS          int
	CurrencyCode               string
	CurrencyMinorUnit          int
	IdempotencyTTL             time.Duration
	VoucherMaxStack            int
	VoucherDefaultPriority     int
	VoucherPerUserLimit        int
	AnalyticsCacheTTL          time.Duration
	AnalyticsDefaultRange      int
	NotifyEmailEnabled         bool
	NotifyEmailFrom            string
	NotifyEmailTopics          map[string]bool
	SMTPHost                   string
	SMTPPort                   int
	SMTPUsername               string
	SMTPPassword               string
	SMTPFrom                   string
	SMTPImplicitTLS            bool
	SMTPAllowInsecureTLS       bool
	SMTPTimeout                time.Duration
	WebhookDeliveryEnabled     bool
	WebhookDefaultMaxAttempts  int
	WebhookBackoffBaseSec      int
	WebhookRequestTimeout      time.Duration
	WebhookAllowInsecureTLS    bool
	WebhookReplayTTL           time.Duration
	EventWorkerConcurrency     int
	CircuitPaymentMinReq       int
	CircuitPaymentFailureRate  float64
	CircuitPaymentOpenFor      time.Duration
	CircuitShippingMinReq      int
	CircuitShippingFailureRate float64
	CircuitShippingOpenFor     time.Duration
	CircuitWebhookMinReq       int
	CircuitWebhookFailureRate  float64
	CircuitWebhookOpenFor      time.Duration
	RetryBase                  time.Duration
	RetryMaxAttempts           int
	RetryJitterPercent         float64
	OutboundTimeout            time.Duration
	QueueVisibilityTimeout     time.Duration
	QueueMaxAttempts           int
	QueueBackoffBase           time.Duration
	QueueBackoffJitter         float64
	QueueDLQRetentionDays      int
	QueueConcurrencyWebhook    int
	QueueConcurrencyEmail      int
	QueueConcurrencyAnalytics  int
	LockTTL                    time.Duration
	LockRetryBackoff           time.Duration
	WorkerShutdownGrace        time.Duration
	WorkerHeartbeatInterval    time.Duration
	WorkerJobSoftDeadline      time.Duration
	APIMaxShutdownGrace        time.Duration
	EnableAPIEmbeddedWorkers   bool
	AdminDLQPageSize           int
	ProductSalesRefresh        time.Duration // worker recompute interval for product_sales (popularity sort); 0 disables

	// JobsConfig holds the worker's periodic job settings (internal/jobs).
	JobsConfig

	// Web push (VAPID). Push is disabled unless both keys are set.
	PushVAPIDPublicKey          string
	PushVAPIDPrivateKey         string
	PushVAPIDSubject            string
	PushTTL                     time.Duration
	PushEndpointAllowedHosts    []string
	PushMaxSubscriptionsPerUser int
	QueueConcurrencyPush        int

	// Outbox relay (cmd/worker) re-dispatching undelivered domain events.
	OutboxRelayInterval    time.Duration
	OutboxRelayMinAge      time.Duration
	OutboxRelayMaxAge      time.Duration
	OutboxRelayMaxAttempts int
}

// DefaultPushEndpointAllowedHosts lists the push services browsers use today.
// Entries starting with "." match any subdomain.
var DefaultPushEndpointAllowedHosts = []string{
	"fcm.googleapis.com",
	".push.services.mozilla.com",
	".notify.windows.com",
	"web.push.apple.com",
	".push.apple.com",
}

// Load reads configuration from environment variables and optional .env files.
func Load() (*Config, error) {
	_ = godotenv.Load()

	k := koanf.New(".")
	if err := k.Load(env.Provider("", ".", func(s string) string { return s }), nil); err != nil {
		return nil, fmt.Errorf("load env: %w", err)
	}

	catalogTTL := parsePositiveIntAllowZero(k.String("REDIS_CACHE_TTL_CATALOG_SEC"), 0)
	if catalogTTL <= 0 {
		catalogTTL = parsePositiveInt(k.String("CATALOG_CACHE_TTL_SEC"), 120)
	}
	analyticsTTL := parsePositiveIntAllowZero(k.String("REDIS_CACHE_TTL_ANALYTICS_SEC"), 0)
	if analyticsTTL <= 0 {
		analyticsTTL = parsePositiveIntAllowZero(k.String("ANALYTICS_CACHE_TTL_SEC"), 120)
	}

	retryBaseMs := parsePositiveIntAllowZero(k.String("RETRY_BASE_MS"), 200)
	queueBackoffBaseMs := parsePositiveIntAllowZero(k.String("QUEUE_BACKOFF_BASE_MS"), 0)
	if queueBackoffBaseMs <= 0 {
		queueBackoffBaseMs = retryBaseMs
	}
	queueJitter := parseFloatAllowZero(k.String("QUEUE_BACKOFF_JITTER_PCT"), 0)
	if queueJitter <= 0 {
		queueJitter = parseFloatAllowZero(k.String("RETRY_JITTER_PCT"), 0.2)
	}

	cfg := &Config{
		AppEnv:                   valueOrDefault(k.String("APP_ENV"), "development"),
		Port:                     valueOrDefault(k.String("PORT"), "8080"),
		DatabaseURL:              k.String("DATABASE_URL"),
		RedisURL:                 k.String("REDIS_URL"),
		RedisCachePrefix:         strings.TrimSpace(valueOrDefault(k.String("REDIS_CACHE_PREFIX"), "cache")),
		QueueRedisPrefix:         strings.TrimSpace(valueOrDefault(k.String("QUEUE_REDIS_PREFIX"), "q")),
		DBMaxOpenConns:           parsePositiveIntAllowZero(k.String("DB_MAX_OPEN_CONNS"), 5),
		DBMaxIdleConns:           parsePositiveIntAllowZero(k.String("DB_MAX_IDLE_CONNS"), 1),
		WorkerDBMaxOpenConns:     parsePositiveIntAllowZero(k.String("WORKER_DB_MAX_OPEN_CONNS"), 2),
		WorkerDBMaxIdleConns:     parsePositiveIntAllowZero(k.String("WORKER_DB_MAX_IDLE_CONNS"), 1),
		DBConnMaxLifetime:        time.Duration(parsePositiveIntAllowZero(k.String("DB_CONN_MAX_LIFETIME_MIN"), 30)) * time.Minute,
		DBStatementCacheCapacity: parsePositiveIntAllowZero(k.String("DB_STATEMENT_CACHE_CAPACITY"), 256),
		HTTPMaxInFlight:          parsePositiveIntAllowZero(k.String("HTTP_MAX_INFLIGHT"), 400),
		JWTSecret:                k.String("JWT_SECRET"),
		JWTIssuer:                strings.TrimSpace(valueOrDefault(k.String("JWT_ISSUER"), "backend-toko")),
		JWTAudience:              strings.TrimSpace(valueOrDefault(k.String("JWT_AUDIENCE"), "toko-frontend")),
		JWTClockSkew:             time.Duration(parsePositiveIntAllowZero(k.String("JWT_CLOCK_SKEW_SEC"), 60)) * time.Second,
		CORSAllowedOrigins:       splitAndTrim(k.String("CORS_ALLOWED_ORIGINS")),
		MidtransServerKey:        k.String("MIDTRANS_SERVER_KEY"),
		MidtransClientKey:        k.String("MIDTRANS_CLIENT_KEY"),
		MidtransBaseURL:          strings.TrimSpace(k.String("MIDTRANS_BASE_URL")),
		XenditSecretKey:          k.String("XENDIT_SECRET_KEY"),
		XenditCallbackToken:      k.String("XENDIT_CALLBACK_TOKEN"),
		XenditBaseURL:            strings.TrimSpace(k.String("XENDIT_BASE_URL")),
		PaymentBankName:          strings.TrimSpace(k.String("PAYMENT_BANK_NAME")),
		PaymentBankAccountName:   strings.TrimSpace(k.String("PAYMENT_BANK_ACCOUNT_NAME")),
		PaymentBankAccountNumber: strings.TrimSpace(k.String("PAYMENT_BANK_ACCOUNT_NUMBER")),
		PaymentQRURL:             strings.TrimSpace(k.String("PAYMENT_QR_URL")),
		PaymentProvider:          strings.ToLower(valueOrDefault(k.String("PAYMENT_PROVIDER"), "midtrans")),
		PaymentSandbox:           parseBool(k.String("PAYMENT_SANDBOX")),
		PaymentIntentTTL:         time.Duration(parsePositiveInt(k.String("PAYMENT_INTENT_EXPIRES_MIN"), 15)) * time.Minute,
		PaymentCallbackBaseURL:   strings.TrimSpace(k.String("PAYMENT_CALLBACK_BASE_URL")),
		RajaOngkirAPIKey:         k.String("RAJAONGKIR_API_KEY"),
		RajaOngkirBaseURL:        strings.TrimSpace(k.String("RAJAONGKIR_BASE_URL")),
		ShippingOriginCode:       valueOrDefault(k.String("SHIPPING_ORIGIN_CODE"), ""),
		ShippingTrackReplayTTL:   time.Duration(parsePositiveInt(k.String("SHIPPING_TRACK_REPLAY_TTL_SEC"), 600)) * time.Second,
		ShippingProvider:         strings.ToLower(valueOrDefault(k.String("SHIPPING_PROVIDER"), "rajaongkir")),
		ShippingCallbackBaseURL:  strings.TrimSpace(k.String("SHIPPING_CALLBACK_BASE_URL")),
		ShippingWebhookSecret:    strings.TrimSpace(k.String("SHIPPING_WEBHOOK_SECRET")),
		NotifyOnShipped:          parseBoolWithDefault(k.String("NOTIFY_ON_SHIPPED"), true),
		NotifyOnOutForDelivery:   parseBoolWithDefault(k.String("NOTIFY_ON_OUT_FOR_DELIVERY"), true),
		NotifyOnDelivered:        parseBoolWithDefault(k.String("NOTIFY_ON_DELIVERED"), true),
		AccessTokenTTL:           parseDuration(k.String("ACCESS_TOKEN_TTL"), "15m"),
		RefreshTokenTTL:          parseDuration(k.String("REFRESH_TOKEN_TTL"), "720h"),
		PasswordResetTTL:         parseDuration(k.String("PASSWORD_RESET_TTL"), "1h"),
		RefreshCookieName:        valueOrDefault(k.String("REFRESH_COOKIE_NAME"), "rt"),
		RefreshCookieDomain:      strings.TrimSpace(k.String("REFRESH_COOKIE_DOMAIN")),
		RefreshCookieSecure:      parseBool(k.String("REFRESH_COOKIE_SECURE")),
		RefreshCookieSameSite:    parseSameSite(k.String("REFRESH_COOKIE_SAMESITE")),
		PublicBaseURL:            strings.TrimSpace(k.String("PUBLIC_BASE_URL")),
		CatalogDefaultPage:       parsePositiveInt(k.String("CATALOG_DEFAULT_PAGE"), 1),
		CatalogDefaultLimit:      parsePositiveInt(k.String("CATALOG_DEFAULT_LIMIT"), 20),
		CatalogMaxLimit:          parsePositiveInt(k.String("CATALOG_MAX_LIMIT"), 100),
		CatalogCacheTTL:          time.Duration(catalogTTL) * time.Second,
		CartTTL:                  time.Duration(parsePositiveInt(k.String("CART_TTL_HOURS"), 168)) * time.Hour,
		PricingTaxRateBPS:        parsePositiveInt(k.String("PRICING_TAX_RATE_BPS"), 1100),
		CurrencyCode:             valueOrDefault(k.String("CURRENCY_CODE"), "IDR"),
		CurrencyMinorUnit:        parsePositiveIntAllowZero(k.String("CURRENCY_MINOR_UNIT"), 0),
		IdempotencyTTL:           time.Duration(parsePositiveInt(k.String("IDEMPOTENCY_TTL_SEC"), 600)) * time.Second,
		VoucherMaxStack:          parsePositiveIntAllowZero(k.String("VOUCHER_MAX_STACK"), 1),
		VoucherDefaultPriority:   parsePositiveIntAllowZero(k.String("VOUCHER_DEFAULT_PRIORITY"), 100),
		VoucherPerUserLimit:      parsePositiveIntAllowZero(k.String("VOUCHER_PER_USER_LIMIT_DEFAULT"), 1),
		AnalyticsCacheTTL:        time.Duration(analyticsTTL) * time.Second,
		AnalyticsDefaultRange:    parsePositiveIntAllowZero(k.String("ANALYTICS_DEFAULT_RANGE_DAYS"), 30),
		NotifyEmailEnabled:       parseBoolWithDefault(k.String("NOTIFY_EMAIL_ENABLED"), true),
		NotifyEmailFrom:          valueOrDefault(k.String("NOTIFY_FROM_EMAIL"), "no-reply@toko.local"),
		NotifyEmailTopics:        parseTopicToggles(k, "NOTIFY_EMAIL_TOPIC_", true),
		SMTPHost:                 strings.TrimSpace(k.String("SMTP_HOST")),
		SMTPPort:                 parsePositiveInt(k.String("SMTP_PORT"), 587),
		SMTPUsername:             k.String("SMTP_USERNAME"),
		SMTPPassword:             k.String("SMTP_PASSWORD"),
		// Falls back to NOTIFY_FROM_EMAIL so a deployment only has to set the
		// sender address once.
		SMTPFrom:                   valueOrDefault(k.String("SMTP_FROM"), valueOrDefault(k.String("NOTIFY_FROM_EMAIL"), "no-reply@toko.local")),
		SMTPImplicitTLS:            parseBool(k.String("SMTP_IMPLICIT_TLS")),
		SMTPAllowInsecureTLS:       parseBool(k.String("SMTP_ALLOW_INSECURE_TLS")),
		SMTPTimeout:                time.Duration(parsePositiveInt(k.String("SMTP_TIMEOUT_SEC"), 10)) * time.Second,
		WebhookDeliveryEnabled:     parseBoolWithDefault(k.String("WEBHOOK_DELIVERY_ENABLED"), true),
		WebhookDefaultMaxAttempts:  parsePositiveIntAllowZero(k.String("WEBHOOK_DEFAULT_MAX_ATTEMPTS"), 6),
		WebhookBackoffBaseSec:      parsePositiveIntAllowZero(k.String("WEBHOOK_BACKOFF_BASE_SEC"), 5),
		WebhookRequestTimeout:      time.Duration(parsePositiveIntAllowZero(k.String("WEBHOOK_REQUEST_TIMEOUT_MS"), 5000)) * time.Millisecond,
		WebhookAllowInsecureTLS:    parseBool(k.String("WEBHOOK_ALLOW_INSECURE_TLS")),
		WebhookReplayTTL:           time.Duration(parsePositiveIntAllowZero(k.String("WEBHOOK_REPLAY_TTL_SEC"), 600)) * time.Second,
		EventWorkerConcurrency:     parsePositiveIntAllowZero(k.String("EVENT_WORKER_CONCURRENCY"), 1),
		CircuitPaymentMinReq:       parsePositiveIntAllowZero(k.String("CB_PAYMENT_MIN_REQUESTS"), 20),
		CircuitPaymentFailureRate:  parseFloatAllowZero(k.String("CB_PAYMENT_FAILURE_RATE_THRESHOLD"), 0.5),
		CircuitPaymentOpenFor:      time.Duration(parsePositiveIntAllowZero(k.String("CB_PAYMENT_OPEN_SEC"), 30)) * time.Second,
		CircuitShippingMinReq:      parsePositiveIntAllowZero(k.String("CB_SHIPPING_MIN_REQUESTS"), 20),
		CircuitShippingFailureRate: parseFloatAllowZero(k.String("CB_SHIPPING_FAILURE_RATE_THRESHOLD"), 0.5),
		CircuitShippingOpenFor:     time.Duration(parsePositiveIntAllowZero(k.String("CB_SHIPPING_OPEN_SEC"), 30)) * time.Second,
		CircuitWebhookMinReq:       parsePositiveIntAllowZero(k.String("CB_WEBHOOK_MIN_REQUESTS"), 5),
		CircuitWebhookFailureRate:  parseFloatAllowZero(k.String("CB_WEBHOOK_FAILURE_RATE_THRESHOLD"), 0.5),
		CircuitWebhookOpenFor:      time.Duration(parsePositiveIntAllowZero(k.String("CB_WEBHOOK_OPEN_SEC"), 30)) * time.Second,
		RetryBase:                  time.Duration(retryBaseMs) * time.Millisecond,
		RetryMaxAttempts:           parsePositiveIntAllowZero(k.String("RETRY_MAX_ATTEMPTS"), 5),
		RetryJitterPercent:         parseFloatAllowZero(k.String("RETRY_JITTER_PCT"), 0.2),
		OutboundTimeout:            time.Duration(parsePositiveIntAllowZero(k.String("OUTBOUND_TIMEOUT_MS"), 5000)) * time.Millisecond,
		QueueVisibilityTimeout:     time.Duration(parsePositiveIntAllowZero(k.String("QUEUE_VISIBILITY_TIMEOUT_SEC"), 60)) * time.Second,
		QueueMaxAttempts:           parsePositiveIntAllowZero(k.String("QUEUE_MAX_ATTEMPTS"), 8),
		QueueBackoffBase:           time.Duration(queueBackoffBaseMs) * time.Millisecond,
		QueueBackoffJitter:         queueJitter,
		QueueDLQRetentionDays:      parsePositiveIntAllowZero(k.String("QUEUE_DLQ_RETENTION_DAYS"), 7),
		QueueConcurrencyWebhook:    parsePositiveIntAllowZero(k.String("QUEUE_CONCURRENCY_WEBHOOK"), 16),
		QueueConcurrencyEmail:      parsePositiveIntAllowZero(k.String("QUEUE_CONCURRENCY_EMAIL"), 8),
		QueueConcurrencyAnalytics:  parsePositiveIntAllowZero(k.String("QUEUE_CONCURRENCY_ANALYTICS"), 4),
		LockTTL:                    time.Duration(parsePositiveIntAllowZero(k.String("LOCK_TTL_SEC"), 45)) * time.Second,
		LockRetryBackoff:           time.Duration(parsePositiveIntAllowZero(k.String("LOCK_RETRY_MS"), 80)) * time.Millisecond,
		WorkerShutdownGrace:        time.Duration(parsePositiveIntAllowZero(k.String("WORKER_SHUTDOWN_GRACE_SEC"), 25)) * time.Second,
		WorkerHeartbeatInterval:    time.Duration(parsePositiveIntAllowZero(k.String("WORKER_HEARTBEAT_SEC"), 5)) * time.Second,
		WorkerJobSoftDeadline:      time.Duration(parsePositiveIntAllowZero(k.String("WORKER_JOB_SOFT_DEADLINE_SEC"), 20)) * time.Second,
		APIMaxShutdownGrace:        time.Duration(parsePositiveIntAllowZero(k.String("API_MAX_SHUTDOWN_GRACE_SEC"), 15)) * time.Second,
		EnableAPIEmbeddedWorkers:   parseBoolWithDefault(k.String("ENABLE_API_EMBEDDED_WORKERS"), false),
		AdminDLQPageSize:           parsePositiveIntAllowZero(k.String("ADMIN_DLQ_PAGE_SIZE"), 50),
		ProductSalesRefresh:        time.Duration(parsePositiveIntAllowZero(k.String("PRODUCT_SALES_REFRESH_SEC"), 300)) * time.Second,

		PushVAPIDPublicKey:          strings.TrimSpace(k.String("PUSH_VAPID_PUBLIC_KEY")),
		PushVAPIDPrivateKey:         strings.TrimSpace(k.String("PUSH_VAPID_PRIVATE_KEY")),
		PushTTL:                     time.Duration(parsePositiveIntAllowZero(k.String("PUSH_TTL_SEC"), 86400)) * time.Second,
		PushEndpointAllowedHosts:    splitAndTrim(strings.ToLower(k.String("PUSH_ENDPOINT_ALLOWED_HOSTS"))),
		PushMaxSubscriptionsPerUser: parsePositiveIntAllowZero(k.String("PUSH_MAX_SUBSCRIPTIONS_PER_USER"), 10),
		QueueConcurrencyPush:        parsePositiveIntAllowZero(k.String("QUEUE_CONCURRENCY_PUSH"), 4),
		OutboxRelayInterval:         time.Duration(parsePositiveIntAllowZero(k.String("OUTBOX_RELAY_INTERVAL_SEC"), 15)) * time.Second,
		OutboxRelayMinAge:           time.Duration(parsePositiveIntAllowZero(k.String("OUTBOX_RELAY_MIN_AGE_SEC"), 30)) * time.Second,
		OutboxRelayMaxAge:           time.Duration(parsePositiveIntAllowZero(k.String("OUTBOX_RELAY_MAX_AGE_SEC"), 86400)) * time.Second,
		OutboxRelayMaxAttempts:      parsePositiveIntAllowZero(k.String("OUTBOX_RELAY_MAX_ATTEMPTS"), 10),

		// Server-side shipping quotes (shipping.Quoter), shared by the quote
		// endpoint, the checkout draft and the checkout. The client's
		// weightGram is ignored; every quote uses SHIPPING_DEFAULT_WEIGHT_GRAM.
		// SHIPPING_COURIERS is the comma-separated courier allow-list.
		// SHIPPING_QUOTE_CACHE_TTL is a Go duration ("0" disables the cache).
		ShippingDefaultWeightGram: parsePositiveInt(k.String("SHIPPING_DEFAULT_WEIGHT_GRAM"), 1000),
		ShippingCouriers:          parseCouriers(k.String("SHIPPING_COURIERS")),
		ShippingQuoteCacheTTL:     parseDuration(k.String("SHIPPING_QUOTE_CACHE_TTL"), "15m"),
	}
	cfg.ShippingProvider = resolveShippingProvider(cfg.AppEnv, cfg.ShippingProvider, cfg.RajaOngkirAPIKey)
	cfg.JobsConfig = loadJobsConfig(k)

	// LOCK_TTL_SEC=0 parses as 0, which Locker treats as "pick a default";
	// keep the documented 45 s instead of a silent 30 s.
	if cfg.LockTTL <= 0 {
		cfg.LockTTL = 45 * time.Second
	}
	if cfg.VoucherMaxStack < 1 {
		cfg.VoucherMaxStack = 1
	}
	if cfg.VoucherDefaultPriority <= 0 {
		cfg.VoucherDefaultPriority = 100
	}
	if cfg.VoucherPerUserLimit < 0 {
		cfg.VoucherPerUserLimit = 0
	}
	if cfg.AnalyticsDefaultRange <= 0 {
		cfg.AnalyticsDefaultRange = 30
	}

	if cfg.WebhookDefaultMaxAttempts <= 0 {
		cfg.WebhookDefaultMaxAttempts = 6
	}
	if cfg.WebhookBackoffBaseSec <= 0 {
		cfg.WebhookBackoffBaseSec = 5
	}
	if cfg.EventWorkerConcurrency <= 0 {
		cfg.EventWorkerConcurrency = 1
	}
	if cfg.CircuitWebhookMinReq <= 0 {
		cfg.CircuitWebhookMinReq = 5
	}
	if cfg.CircuitWebhookFailureRate <= 0 {
		cfg.CircuitWebhookFailureRate = 0.5
	}
	if cfg.CircuitWebhookOpenFor <= 0 {
		cfg.CircuitWebhookOpenFor = 30 * time.Second
	}
	if cfg.CircuitPaymentFailureRate <= 0 {
		cfg.CircuitPaymentFailureRate = 0.5
	}
	if cfg.CircuitPaymentMinReq <= 0 {
		cfg.CircuitPaymentMinReq = 20
	}
	if cfg.CircuitPaymentOpenFor <= 0 {
		cfg.CircuitPaymentOpenFor = 30 * time.Second
	}
	if cfg.CircuitShippingFailureRate <= 0 {
		cfg.CircuitShippingFailureRate = 0.5
	}
	if cfg.CircuitShippingMinReq <= 0 {
		cfg.CircuitShippingMinReq = 20
	}
	if cfg.CircuitShippingOpenFor <= 0 {
		cfg.CircuitShippingOpenFor = 30 * time.Second
	}
	if cfg.QueueConcurrencyWebhook <= 0 {
		cfg.QueueConcurrencyWebhook = 1
	}
	if cfg.QueueConcurrencyEmail <= 0 {
		cfg.QueueConcurrencyEmail = 1
	}
	if cfg.QueueConcurrencyAnalytics <= 0 {
		cfg.QueueConcurrencyAnalytics = 1
	}
	if cfg.QueueMaxAttempts <= 0 {
		cfg.QueueMaxAttempts = 8
	}
	if cfg.QueueBackoffBase <= 0 {
		cfg.QueueBackoffBase = cfg.RetryBase
	}
	if cfg.QueueBackoffJitter <= 0 {
		cfg.QueueBackoffJitter = cfg.RetryJitterPercent
	}
	if cfg.QueueDLQRetentionDays <= 0 {
		cfg.QueueDLQRetentionDays = 7
	}
	if cfg.WorkerHeartbeatInterval <= 0 {
		cfg.WorkerHeartbeatInterval = 5 * time.Second
	}
	if cfg.WorkerJobSoftDeadline <= 0 {
		cfg.WorkerJobSoftDeadline = cfg.QueueVisibilityTimeout / 2
		if cfg.WorkerJobSoftDeadline <= 0 {
			cfg.WorkerJobSoftDeadline = 20 * time.Second
		}
	}
	if cfg.AdminDLQPageSize <= 0 {
		cfg.AdminDLQPageSize = 50
	}
	if cfg.NotifyEmailTopics == nil {
		cfg.NotifyEmailTopics = parseTopicToggles(k, "NOTIFY_EMAIL_TOPIC_", true)
	}

	if cfg.ShippingOriginCode == "" {
		cfg.ShippingOriginCode = "KOTA_KEDIRI"
	}

	if cfg.CatalogDefaultPage < 1 {
		cfg.CatalogDefaultPage = 1
	}
	if cfg.CatalogMaxLimit < 1 {
		cfg.CatalogMaxLimit = 100
	}
	if cfg.CatalogDefaultLimit < 1 {
		cfg.CatalogDefaultLimit = 20
	}
	if cfg.CatalogDefaultLimit > cfg.CatalogMaxLimit {
		cfg.CatalogDefaultLimit = cfg.CatalogMaxLimit
	}

	if cfg.RefreshCookieSameSite == http.SameSiteDefaultMode {
		cfg.RefreshCookieSameSite = http.SameSiteLaxMode
	}
	if strings.TrimSpace(cfg.RefreshCookieName) == "" {
		cfg.RefreshCookieName = "rt"
	}
	if cfg.PublicBaseURL != "" {
		cfg.PublicBaseURL = strings.TrimRight(cfg.PublicBaseURL, "/")
	}
	if cfg.PaymentCallbackBaseURL != "" {
		cfg.PaymentCallbackBaseURL = strings.TrimRight(cfg.PaymentCallbackBaseURL, "/")
	}
	if cfg.ShippingCallbackBaseURL != "" {
		cfg.ShippingCallbackBaseURL = strings.TrimRight(cfg.ShippingCallbackBaseURL, "/")
	}
	if cfg.MidtransBaseURL == "" {
		if cfg.PaymentSandbox {
			cfg.MidtransBaseURL = "https://app.sandbox.midtrans.com"
		} else {
			cfg.MidtransBaseURL = "https://app.midtrans.com"
		}
	}
	if cfg.XenditBaseURL == "" {
		cfg.XenditBaseURL = "https://api.xendit.co"
	}

	if cfg.CurrencyCode == "" {
		cfg.CurrencyCode = "IDR"
	}

	if cfg.DBMaxOpenConns <= 0 {
		cfg.DBMaxOpenConns = 5
	}
	if cfg.DBMaxIdleConns <= 0 {
		cfg.DBMaxIdleConns = 1
	}
	if cfg.DBMaxIdleConns > cfg.DBMaxOpenConns {
		cfg.DBMaxIdleConns = cfg.DBMaxOpenConns
	}

	if cfg.WorkerDBMaxOpenConns <= 0 {
		cfg.WorkerDBMaxOpenConns = 2
	}
	if cfg.WorkerDBMaxIdleConns <= 0 {
		cfg.WorkerDBMaxIdleConns = 1
	}
	if cfg.WorkerDBMaxIdleConns > cfg.WorkerDBMaxOpenConns {
		cfg.WorkerDBMaxIdleConns = cfg.WorkerDBMaxOpenConns
	}
	if cfg.DBConnMaxLifetime <= 0 {
		cfg.DBConnMaxLifetime = 30 * time.Minute
	}
	if cfg.DBStatementCacheCapacity < 0 {
		cfg.DBStatementCacheCapacity = 0
	}
	if cfg.HTTPMaxInFlight <= 0 {
		cfg.HTTPMaxInFlight = 400
	}
	if cfg.RedisCachePrefix == "" {
		cfg.RedisCachePrefix = "cache"
	}
	if cfg.CatalogCacheTTL <= 0 {
		cfg.CatalogCacheTTL = 120 * time.Second
	}
	if cfg.AnalyticsCacheTTL <= 0 {
		cfg.AnalyticsCacheTTL = 120 * time.Second
	}

	if err := applyPushDefaults(cfg, k.String("PUSH_VAPID_SUBJECT")); err != nil {
		return nil, err
	}

	if cfg.DatabaseURL == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	if cfg.RedisURL == "" {
		return nil, errors.New("REDIS_URL is required")
	}
	if cfg.JWTSecret == "" {
		return nil, errors.New("JWT_SECRET is required")
	}
	if err := validateProduction(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

// PushEnabled reports whether web push is configured (both VAPID keys set).
func (c *Config) PushEnabled() bool {
	return c != nil && c.PushVAPIDPublicKey != "" && c.PushVAPIDPrivateKey != ""
}

// applyPushDefaults validates the web push and outbox relay settings and fills
// in defaults. Missing VAPID keys are not an error (push is simply disabled);
// exactly one key is, because it can only be a mistake.
func applyPushDefaults(cfg *Config, rawSubject string) error {
	if (cfg.PushVAPIDPublicKey == "") != (cfg.PushVAPIDPrivateKey == "") {
		return errors.New("PUSH_VAPID_PUBLIC_KEY and PUSH_VAPID_PRIVATE_KEY must be set together (or both left empty to disable web push)")
	}
	if cfg.PushEnabled() {
		if err := validateVAPIDKeys(cfg.PushVAPIDPublicKey, cfg.PushVAPIDPrivateKey); err != nil {
			return err
		}
	}
	if strings.TrimSpace(rawSubject) == "" {
		rawSubject = cfg.NotifyEmailFrom
	}
	subject, err := normalizeVAPIDSubject(rawSubject)
	if err != nil {
		if cfg.PushEnabled() {
			return err
		}
		// Push is disabled; a bad default (e.g. NOTIFY_FROM_EMAIL) must not
		// stop the app from booting.
		subject = ""
	}
	cfg.PushVAPIDSubject = subject
	if cfg.PushTTL <= 0 {
		cfg.PushTTL = 24 * time.Hour
	}
	if len(cfg.PushEndpointAllowedHosts) == 0 {
		cfg.PushEndpointAllowedHosts = append([]string(nil), DefaultPushEndpointAllowedHosts...)
	}
	if cfg.PushMaxSubscriptionsPerUser <= 0 {
		cfg.PushMaxSubscriptionsPerUser = 1
	}
	if cfg.QueueConcurrencyPush <= 0 {
		cfg.QueueConcurrencyPush = 1
	}
	if cfg.OutboxRelayInterval <= 0 {
		cfg.OutboxRelayInterval = 15 * time.Second
	}
	if cfg.OutboxRelayMinAge <= 0 {
		cfg.OutboxRelayMinAge = 30 * time.Second
	}
	if cfg.OutboxRelayMaxAge <= 0 {
		cfg.OutboxRelayMaxAge = 24 * time.Hour
	}
	if cfg.OutboxRelayMaxAttempts <= 0 {
		cfg.OutboxRelayMaxAttempts = 10
	}
	return nil
}

// normalizeVAPIDSubject returns the VAPID "sub" claim as exactly one of
// "mailto:<addr>" or "https://...". Accepted inputs: "addr", "mailto:addr" (any
// case) and "https://...".
func normalizeVAPIDSubject(raw string) (string, error) {
	errInvalid := errors.New("PUSH_VAPID_SUBJECT must be an email address, mailto: URL or https URL")
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", errInvalid
	}
	if isHTTPSURL(value) {
		return value, nil
	}
	if len(value) >= len("mailto:") && strings.EqualFold(value[:len("mailto:")], "mailto:") {
		value = value[len("mailto:"):]
	}
	if strings.ContainsAny(value, " \t:/") {
		return "", errInvalid
	}
	at := strings.Index(value, "@")
	if at <= 0 || at == len(value)-1 || strings.Count(value, "@") != 1 {
		return "", errInvalid
	}
	return "mailto:" + value, nil
}

// resolveShippingProvider keeps local development independent of external
// shipping credentials. The fallback is intentionally limited to development;
// production validation rejects mock providers instead of silently using one.
func resolveShippingProvider(appEnv, provider, apiKey string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		provider = "rajaongkir"
	}
	if strings.EqualFold(strings.TrimSpace(appEnv), "development") && provider == "rajaongkir" && strings.TrimSpace(apiKey) == "" {
		return "rajaongkir-mock"
	}
	return provider
}

func validateProduction(cfg *Config) error {
	if !strings.EqualFold(strings.TrimSpace(cfg.AppEnv), "production") {
		return nil
	}

	if len([]byte(cfg.JWTSecret)) < 32 || strings.EqualFold(strings.TrimSpace(cfg.JWTSecret), "change-me") {
		return errors.New("production JWT_SECRET must be a random value of at least 32 bytes")
	}
	if !cfg.RefreshCookieSecure {
		return errors.New("production REFRESH_COOKIE_SECURE must be true")
	}
	if cfg.PaymentSandbox {
		return errors.New("production PAYMENT_SANDBOX must be false")
	}
	if cfg.SMTPAllowInsecureTLS {
		return errors.New("production SMTP_ALLOW_INSECURE_TLS must be false")
	}
	if parseBool(os.Getenv("OBS_ENABLE_PPROF")) && (strings.TrimSpace(os.Getenv("SECURE_PPROF_BASIC_AUTH_USER")) == "" || strings.TrimSpace(os.Getenv("SECURE_PPROF_BASIC_AUTH_PASS")) == "") {
		return errors.New("production pprof requires SECURE_PPROF_BASIC_AUTH_USER and SECURE_PPROF_BASIC_AUTH_PASS")
	}
	if cfg.NotifyEmailEnabled && strings.TrimSpace(cfg.SMTPHost) == "" {
		return errors.New("production SMTP_HOST is required when transactional email is enabled")
	}
	if !isHTTPSURL(cfg.PublicBaseURL) {
		return errors.New("production PUBLIC_BASE_URL must be an https URL")
	}

	origins := cfg.CORSAllowedOrigins
	if override := splitAndTrim(os.Getenv("SECURITY_ALLOWED_ORIGINS")); len(override) > 0 {
		origins = override
	}
	if len(origins) == 0 {
		return errors.New("production CORS_ALLOWED_ORIGINS or SECURITY_ALLOWED_ORIGINS is required")
	}
	for _, origin := range origins {
		if origin == "*" || !isHTTPSOrigin(origin) {
			return fmt.Errorf("production CORS origin must be an https origin, got %q", origin)
		}
	}

	switch cfg.PaymentProvider {
	case "midtrans":
		if strings.TrimSpace(cfg.MidtransServerKey) == "" {
			return errors.New("production MIDTRANS_SERVER_KEY is required for the midtrans provider")
		}
	case "xendit":
		if strings.TrimSpace(cfg.XenditSecretKey) == "" {
			return errors.New("production XENDIT_SECRET_KEY is required for the xendit provider")
		}
	default:
		return fmt.Errorf("unsupported production payment provider %q", cfg.PaymentProvider)
	}

	if cfg.ShippingProvider != "rajaongkir" {
		return fmt.Errorf("unsupported production shipping provider %q", cfg.ShippingProvider)
	}
	if strings.TrimSpace(cfg.RajaOngkirAPIKey) == "" {
		return errors.New("production RAJAONGKIR_API_KEY is required")
	}
	return nil
}

func isHTTPSURL(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	return err == nil && parsed.Scheme == "https" && parsed.Hostname() != ""
}

func isHTTPSOrigin(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	return err == nil && parsed.Scheme == "https" && parsed.Hostname() != "" && parsed.Path == "" && parsed.RawQuery == "" && parsed.Fragment == ""
}

// HTTPAddr returns the address the HTTP server should bind to.
func (c *Config) HTTPAddr() string {
	port := strings.TrimSpace(c.Port)
	if port == "" {
		port = "8080"
	}
	if strings.HasPrefix(port, ":") {
		return port
	}
	return ":" + port
}

func splitAndTrim(value string) []string {
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

func parseTopicToggles(k *koanf.Koanf, prefix string, fallback bool) map[string]bool {
	topics := events.DefaultTopics()
	toggles := make(map[string]bool, len(topics))
	for _, topic := range topics {
		key := prefix + strings.ToUpper(strings.ReplaceAll(topic, ".", "_"))
		toggles[topic] = parseBoolWithDefault(k.String(key), fallback)
	}
	return toggles
}

// parseCouriers lower-cases a comma-separated courier list; empty means "jne".
func parseCouriers(value string) []string {
	var out []string
	for _, c := range splitAndTrim(value) {
		out = append(out, strings.ToLower(c))
	}
	if len(out) == 0 {
		return []string{"jne"}
	}
	return out
}

func valueOrDefault(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

func parseDuration(value, fallback string) time.Duration {
	base := strings.TrimSpace(value)
	if base == "" {
		base = fallback
	}
	d, err := time.ParseDuration(base)
	if err != nil {
		d, _ = time.ParseDuration(fallback)
	}
	return d
}

func parsePositiveInt(value string, fallback int) int {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func parsePositiveIntAllowZero(value string, fallback int) int {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil || parsed < 0 {
		return fallback
	}
	return parsed
}

func parseBool(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func parseBoolWithDefault(value string, fallback bool) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fallback
	}
	return parseBool(trimmed)
}

func parseFloatAllowZero(value string, fallback float64) float64 {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || parsed < 0 {
		return fallback
	}
	return parsed
}

func parseSameSite(value string) http.SameSite {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "strict":
		return http.SameSiteStrictMode
	case "none":
		return http.SameSiteNoneMode
	case "lax":
		return http.SameSiteLaxMode
	default:
		return http.SameSiteDefaultMode
	}
}

// MustLoad behaves like Load but panics on error. Useful for tests and command entrypoints.
func MustLoad() *Config {
	cfg, err := Load()
	if err != nil {
		panic(err)
	}
	return cfg
}

// LoadForTests allows tests to override environment variables without touching the real environment.
func LoadForTests(env map[string]string) (*Config, error) {
	original := make(map[string]string, len(env))
	for key := range env {
		original[key] = os.Getenv(key)
		if err := setEnvVar(key, env[key]); err != nil {
			return nil, err
		}
	}
	cfg, err := Load()
	restoreErr := restoreEnv(original)
	if err != nil {
		return nil, err
	}
	return cfg, restoreErr
}

func setEnvVar(key, value string) error {
	if value == "" {
		return os.Unsetenv(key)
	}
	return os.Setenv(key, value)
}

func restoreEnv(values map[string]string) error {
	var errs []string
	for key, value := range values {
		if err := setEnvVar(key, value); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", key, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("restore env: %s", strings.Join(errs, "; "))
	}
	return nil
}
