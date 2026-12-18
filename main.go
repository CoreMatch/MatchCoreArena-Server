package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strconv"

	"github.com/gin-gonic/gin"

	"MatchCoreArena-Server/api"
	"MatchCoreArena-Server/api/handler"
	"MatchCoreArena-Server/config"
	"MatchCoreArena-Server/internal/auth"
	"MatchCoreArena-Server/internal/service"
	"MatchCoreArena-Server/migrate"
	"MatchCoreArena-Server/redis"
)

func main() {
	// 1. 加载并校验应用配置（版本化、严格校验 + 自动迁移）
	appCfg, err := config.Load("")
	if err != nil {
		log.Fatalf("加载应用配置失败: %v", err)
	}
	log.Printf("应用配置加载完成，当前版本: %s", appCfg.Version)

	if id, secret := os.Getenv("MCA_CLIENT_ID"), os.Getenv("MCA_CLIENT_SECRET"); id != "" || secret != "" {
		if id == "" || secret == "" {
			log.Fatal("MCA_CLIENT_ID and MCA_CLIENT_SECRET must be supplied together")
		}
		appCfg.Auth.HRPAuth.ServiceClientID, appCfg.Auth.HRPAuth.ServiceClientSecret = id, secret
	}
	rwDirectory, pollRW, rwVerifier, rwSources, applyRWBinding, err := configureRWDirectory(
		appCfg.RW, appCfg.Auth.HRPAuth.ServiceClientID, appCfg.Auth.HRPAuth.ServiceClientSecret)
	if err != nil {
		log.Fatalf("configure RW directory: %v", err)
	}

	// 2. 使用应用配置构建数据库迁移配置
	migrateCfg := &migrate.Config{
		DBHost:     appCfg.Database.Host,
		DBPort:     strconv.Itoa(appCfg.Database.Port),
		DBUser:     appCfg.Database.User,
		DBPassword: appCfg.Database.Password,
		DBName:     appCfg.Database.Name,
	}

	// 3. 执行数据库迁移
	log.Println("初始化数据库迁移...")
	if err := migrate.RunMigrations(migrateCfg); err != nil {
		log.Fatalf("数据库迁移失败: %v", err)
	}

	// 4. 初始化数据库连接（供 service 层使用）
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&parseTime=true",
		appCfg.Database.User, appCfg.Database.Password,
		appCfg.Database.Host, appCfg.Database.Port, appCfg.Database.Name)
	// The driver decodes TIMESTAMP as UTC. Use the same clock for NOW()
	// and invitation expiry even when MariaDB runs in a local time zone.
	dsn += "&time_zone=%27%2B00%3A00%27"
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		log.Fatalf("数据库连接失败: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(appCfg.Database.MaxOpenConns)
	db.SetMaxIdleConns(appCfg.Database.MaxIdleConns)
	if err := db.Ping(); err != nil {
		log.Fatalf("数据库 Ping 失败: %v", err)
	}
	log.Println("数据库连接成功")

	// 5. 初始化 Redis
	redisClient, err := redis.Init(&redis.Config{
		Host:     appCfg.Redis.Host,
		Port:     strconv.Itoa(appCfg.Redis.Port),
		Password: appCfg.Redis.Password,
		DB:       appCfg.Redis.DB,
	})
	if err != nil {
		log.Fatalf("Redis 连接失败: %v", err)
	}
	defer redisClient.Close()
	log.Println("Redis 连接成功")

	// 6. 初始化 Armorial 客户端（启动时校验 Armorial 可达性）
	hrpauthClient, err := auth.NewClient(
		appCfg.Auth.HRPAuth.BaseURL,
		appCfg.Auth.HRPAuth.PublicClientID,
		appCfg.Auth.HRPAuth.ServiceClientID,
		appCfg.Auth.HRPAuth.ServiceClientSecret,
	)
	if err != nil {
		log.Fatalf("初始化 Armorial 客户端失败: %v", err)
	}
	log.Println("Armorial 客户端初始化成功")
	if appCfg.Auth.HRPAuth.ServiceClientID == "" || appCfg.Auth.HRPAuth.ServiceClientSecret == "" {
		log.Println("警告: auth.hrpauth.service_client_id/secret 未配置，结算参与者身份解析（服务间接点）将失败")
	}
	var rwAuthorization *handler.RWAuthorizationHandler
	if len(rwSources) != 0 {
		rwAuthorization = handler.NewRWAuthorizationHandler(
			service.NewRWAttemptStore(db, applyRWBinding), hrpauthClient, rwVerifier, rwDirectory, rwSources)
		if rwAuthorization == nil {
			log.Fatal("RW authorization configuration is incomplete")
		}
	}

	// 7. 加载高权限服务凭据 (tokens.yaml)
	// 路径优先级：环境变量 MCA_TOKENS_PATH > 配置 auth.tokens_path > 默认值。
	tokensPath := appCfg.Auth.TokensPath
	if tokensPath == "" {
		tokensPath = "config/tokens.yaml"
	}
	if v := os.Getenv("MCA_TOKENS_PATH"); v != "" {
		tokensPath = v
	}
	tokenStore, err := auth.LoadTokenStore(tokensPath)
	if err != nil {
		log.Printf("警告: 加载 tokens.yaml 失败 (可能不存在): %v", err)
	}

	// 8. 创建 token verifier（支持 Armorial、运维 Token 和 Service Token）
	tokenVerifier := auth.NewTokenVerifier(hrpauthClient, redisClient, appCfg.Auth.MaintenanceToken, tokenStore)

	// 9. 初始化 Gin 路由
	r := gin.Default()
	api.Register(r, db, hrpauthClient, tokenVerifier, redisClient, appCfg.Version, *appCfg, rwDirectory, rwAuthorization)
	if pollRW != nil {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go pollRW(ctx)
	}

	// 10. 启动匹配引擎（后台周期扫描队列成局）
	if appCfg.Matchmaking.Enabled {
		engine := service.NewMatchmakingEngine(db, appCfg.Matchmaking)
		engine.Start(context.Background())
		log.Printf("匹配引擎已启动（周期 %ds，超时 %ds，模式 %d 种）",
			appCfg.Matchmaking.TickSeconds, appCfg.Matchmaking.QueueTimeoutSeconds, len(appCfg.Matchmaking.Modes))
	}

	// 11. 启动服务器
	addr := appCfg.Server.Host + ":" + strconv.Itoa(appCfg.Server.Port)
	log.Printf("HTTP 服务启动于 %s", addr)
	if err := r.Run(addr); err != nil {
		log.Fatalf("HTTP 服务启动失败: %v", err)
	}
}
