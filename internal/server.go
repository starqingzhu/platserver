package internal

import (
	"common/config"
	"common/defines"
	cetcd "common/etcd"
	"fmt"
	"golib/etcd"
	gohttp "golib/http"
	"golib/node"
	"golib/utils"
	"golib/yamlcfg"
	"golib/zaplog"
	"path/filepath"
	"platserver/internal/dispatch"
	"platserver/internal/handler"
	"platserver/internal/module/notify"
	hrouter "platserver/internal/router/http"
	rpcservice "platserver/internal/router/rpc"
	"reflect"

	"github.com/gin-gonic/gin"
)

type Server struct {
	GitCommitSha1 string
	CompileDate   string

	devopsStop func() // 停止 .devops.yaml 热加载监控
}

func (s *Server) Name() string {
	return defines.PlatServer.String()
}

func (s *Server) Run(closeChan chan struct{}) {
	gohttp.Main.Run()
	<-closeChan
}

func (s *Server) LoadConfig() {
	cfg, ok := yamlcfg.LoadYamlCfg()
	if !ok {
		zaplog.LoggerSugar.Fatalf("LoadConfig: failed to load YAML configuration file")
		return
	}

	config.Default.Game = cfg.Game
	config.Default.Cluster = cfg.Cluster
	config.Default.ModuleName = cfg.Module
	config.Default.ConfigDir = cfg.ConfigDir
	config.Default.HttpCfg = cfg.HttpCfg
	config.Default.RpcCfg = cfg.RpcCfg
	config.Default.LogCfg = cfg.LogCfg
	config.Default.PprofCfg = cfg.PprofCfg
	config.Default.EtcdCfg = buildEtcdConfig(cfg)

	zaplog.LoggerSugar.Infof("LoadConfig: configuration loaded successfully")
}

// buildEtcdConfig 由 yaml 配置构建 etcd 配置（启动加载与热加载比较共用）
func buildEtcdConfig(cfg *yamlcfg.YamlCfg) etcd.EtcdConfig {
	var ec etcd.EtcdConfig
	if len(cfg.Etcd) > 0 {
		etcdCfg := cfg.Etcd[0]
		etcdHost := fmt.Sprintf("%s:%d", etcdCfg.Host, etcdCfg.Port)
		ec.EndPoints = []string{etcdHost}
		ec.Username = etcdCfg.Username
		ec.Password = etcdCfg.Password
	}
	return ec
}

// startDevopsWatcher 监控 bin/.devops.yaml，变更后热加载动态配置项。
func (s *Server) startDevopsWatcher() {
	stop, err := yamlcfg.WatchYamlCfg(s.applyHotReloadConfig)
	if err != nil {
		zaplog.LoggerSugar.Warnf("startDevopsWatcher: %v", err)
		return
	}
	s.devopsStop = stop
}

// applyHotReloadConfig 应用 .devops.yaml 中允许热生效的字段。
// 只赋值运行时可生效的部分：rpc.server/client、logCfg.developMode 等在启动时固化
// （rpc 客户端超时随连接建立固化），保持 config.Default 与"当前实际生效的配置"一致，
// 不做整块结构体赋值。
// 连接/绑定类字段（game/cluster/module/configDir/lbs/redis/etcd/mongodb/http/metricsCfg/pprof）
// 修改后仅告警提示需重启，见 warnStaticFieldsIfChanged。
func (s *Server) applyHotReloadConfig(cfg *yamlcfg.YamlCfg) {
	config.Default.LogCfg.LogLevel = cfg.LogCfg.LogLevel
	zaplog.UpdateAllNamedLogLevels(cfg.LogCfg.LogLevel)

	zaplog.LoggerSugar.Infof("applyHotReloadConfig: 热生效 logCfg.logLevel(%s)", cfg.LogCfg.LogLevel)
	s.warnStaticFieldsIfChanged(cfg)
}

// warnStaticFieldsIfChanged 对比新配置与当前生效配置，启动时固化的字段被修改时告警提示需重启。
// 包括：连接/绑定类字段，以及热加载字段中启动时固化的子字段（rpc.server/client、logCfg.developMode）。
// platserver 启动时未从 yaml 构建 redis/mongodb 配置（不使用），故不参与比较。
func (s *Server) warnStaticFieldsIfChanged(cfg *yamlcfg.YamlCfg) {
	var changed []string
	if cfg.Game != config.Default.Game {
		changed = append(changed, "game")
	}
	if cfg.Cluster != config.Default.Cluster {
		changed = append(changed, "cluster")
	}
	if cfg.Module != config.Default.ModuleName {
		changed = append(changed, "module")
	}
	if cfg.ConfigDir != config.Default.ConfigDir {
		changed = append(changed, "configDir")
	}
	if !reflect.DeepEqual(cfg.LbsCfg, config.Default.LbsCfg) {
		changed = append(changed, "lbs")
	}
	if !reflect.DeepEqual(cfg.HttpCfg, config.Default.HttpCfg) {
		changed = append(changed, "http")
	}
	if !reflect.DeepEqual(cfg.PprofCfg, config.Default.PprofCfg) {
		changed = append(changed, "pprof")
	}
	if !reflect.DeepEqual(cfg.MetricsCfg, config.Default.MetricsCfg) {
		changed = append(changed, "metricsCfg")
	}
	if etcdCfg := buildEtcdConfig(cfg); !reflect.DeepEqual(etcdCfg, config.Default.EtcdCfg) {
		changed = append(changed, "etcd")
	}
	if !reflect.DeepEqual(cfg.RpcCfg.Server, config.Default.RpcCfg.Server) {
		changed = append(changed, "rpc.server")
	}
	if !reflect.DeepEqual(cfg.RpcCfg.Client, config.Default.RpcCfg.Client) {
		changed = append(changed, "rpc.client")
	}
	if cfg.LogCfg.DevelopMode != config.Default.LogCfg.DevelopMode {
		changed = append(changed, "logCfg.developMode")
	}
	if len(changed) > 0 {
		zaplog.LoggerSugar.Warnf("applyHotReloadConfig: 以下字段已修改但需重启进程才能生效: %v", changed)
	}
}

func (s *Server) OnInit() {
	// watch bin/.devops.yaml，热加载动态配置项（LoadConfig 已在此前完成配置加载）
	s.startDevopsWatcher()

	s.initServerNodeInfo()

	cetcd.InitAndWatchServerType(false, defines.PlatServer.String())

	s.initConfigFiles()

	if err := handler.RegisterAll(dispatch.Main); err != nil {
		zaplog.LoggerSugar.Fatalf("RegisterAll dispatch commands failed: %v", err)
	}

	rpcservice.InitAllRPC()

	s.initHTTPServer()

	cetcd.RefreshNodeStateInNormal()

	zaplog.LoggerSugar.Infof("platserver init complete, commitId:%s, compileDate:%s", s.GitCommitSha1, s.CompileDate)
}

func (s *Server) OnClose() {
	notify.Shutdown()
	rpcservice.Close()
	cetcd.Close()

	// 停止 .devops.yaml 热加载监控
	if s.devopsStop != nil {
		s.devopsStop()
		s.devopsStop = nil
	}
}

// initConfigFiles 加载 config 目录下的业务配置文件。
func (s *Server) initConfigFiles() {
	execPath, ok := utils.GetExecCurrentPath()
	if !ok {
		zaplog.LoggerSugar.Fatalf("initConfigFiles: failed to get executable path")
	}

	relativeConfigDir := config.Default.GetConfigDir()
	configDir, err := filepath.Abs(filepath.Join(execPath, relativeConfigDir))
	if err != nil {
		zaplog.LoggerSugar.Fatalf("initConfigFiles: failed to resolve config path, err: %v", err)
	}

	zaplog.LoggerSugar.Infof("initConfigFiles: loading from %s", configDir)

	if err := notify.LoadConfig(configDir); err != nil {
		zaplog.LoggerSugar.Fatalf("initConfigFiles: failed to load notify config, err: %v", err)
	}
}

func (s *Server) initHTTPServer() {
	gin.SetMode(gin.ReleaseMode)
	gohttp.InitMainServer(config.Default.HttpCfg)
	hrouter.InitRouter(gohttp.Main.Engine)
	zaplog.LoggerSugar.Infof("initHTTPServer: HTTP server initialized on %s", config.Default.HttpCfg.HttpListenAddr)
}

func (s *Server) initServerNodeInfo() {
	rpcAddr, err := utils.GenerateRegServerAddr(config.Default.RpcCfg.Server.Address)
	if err != nil {
		zaplog.LoggerSugar.Fatalf("initServerNodeInfo: failed to generate rpc addr, err: %v", err)
		panic(err)
	}

	node.Init(
		config.Default.Cluster,
		rpcAddr,
		rpcAddr,
		defines.PlatServer.String(),
		node.ServiceState_Normal,
		"",
		s.GitCommitSha1,
		s.CompileDate,
	)

	zaplog.LoggerSugar.Infof("initServerNodeInfo: node initialized, cluster=%s, addr=%s, type=%s",
		config.Default.Cluster, rpcAddr, defines.PlatServer.String())
}
