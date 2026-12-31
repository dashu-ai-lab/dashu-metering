// Command metering 是唯一组合根：一个 HTTPS 监听承载 18 项私有操作。
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/dbconn"
	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/meterstore"
	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/tariffstore"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

const shutdownWait = 5 * time.Second

func main() {
	check := flag.Bool("check", false, "validate host dependencies without binding")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// 只返回配置项或失败环节，不输出连接串、证书正文或账户信息。
	if err := run(ctx, os.Getenv, *check); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run(ctx context.Context, getenv func(string) string, check bool) error {
	cfg, err := Load(getenv)
	if err != nil {
		return err
	}
	meterDB, err := dbconn.OpenDB(cfg.MeterDSN)
	if err != nil {
		return specconst.Fail(specconst.CodeDatabase, "计量库不可用", err)
	}
	defer meterDB.Close()
	tariffDB, err := dbconn.OpenDB(cfg.TariffDSN)
	if err != nil {
		return specconst.Fail(specconst.CodeDependency, "费率库不可用", err)
	}
	defer tariffDB.Close()
	budget, err := meterstore.NewBudgetProjection(meterDB)
	if err != nil {
		return err
	}
	tariff, err := tariffstore.NewTariffPreview(ctx, tariffDB)
	if err != nil {
		return err
	}
	meterStore, err := meterstore.NewMeterStore(meterDB)
	if err != nil {
		return err
	}
	unit, err := meterstore.NewMeterUnitOfWork(meterStore)
	if err != nil {
		return err
	}
	scanner, err := meterstore.NewRecoveryScanner(meterDB)
	if err != nil {
		return err
	}
	quota, err := quotaHandlers(meterDB)
	if err != nil {
		return err
	}
	usageProjection, err := meterstore.NewUsageProjection(meterDB)
	if err != nil {
		return err
	}
	admission := &transport.AdmissionHandlers{Services: map[string]transport.AdmissionService{
		"reserveAndAdmitBackgroundInvocation": admissionService(unit),
		"settleInvocation":                    settlementService(unit),
		"releaseInvocation":                   releaseService(unit),
		"reconcileInvocation":                 reconciliationService(unit, scanner)}}
	handlers, err := assemble(dependencies{cfg: cfg, budget: budget, tariff: tariff,
		admission: admission, quota: quota, usage: usageHandlers(usageProjection, nil)})
	if err != nil {
		return err
	}
	// 验真器未装配时授权表按 default: DENY 拒绝，不以 Mock 身份放行。
	auth := &transport.Authorizer{Audiences: cfg.Audiences, Actions: cfg.Actions,
		Tenant: cfg.Tenant, Environment: cfg.Environment, TaskLeaf: cfg.TaskLeaf.Raw}
	router, err := transport.NewRouter(handlers, auth.Guard)
	if err != nil {
		return err
	}
	if err = router.RegisterCandidates(candidateBranches(cfg)); err != nil {
		return err
	}
	if check {
		if err := verifyRoles(ctx, meterDB, tariffDB); err != nil {
			return err
		}
		return nil
	}
	return serve(ctx, cfg, router)
}

// quotaHandlers 由 meter 单库装配余额／周期只读端口与调额命令仓储。
// 审批受理／消费权威未获会签装配，申请与办理校验通过后按 503003 失败关闭；
// 列表在线判权修订端口同样未装配，校验通过后按 503002 失败关闭。
func quotaHandlers(meterDB *sql.DB) (*transport.QuotaHandlers, error) {
	balance, err := meterstore.NewQuotaBalance(meterDB)
	if err != nil {
		return nil, err
	}
	periods, err := meterstore.NewQuotaPeriods(meterDB)
	if err != nil {
		return nil, err
	}
	store, err := meterstore.NewQuotaChangeStore(meterDB)
	if err != nil {
		return nil, err
	}
	accounts, err := meterstore.NewQuotaAccountReader(meterDB)
	if err != nil {
		return nil, err
	}
	quota := &transport.QuotaHandlers{Balance: balance}
	quota.Services = map[string]transport.QuotaService{
		"listQuotaAccounts":      quotaListService(nil, accounts),
		"requestQuotaChange":     quotaRequestService(nil, periods, store),
		"fulfillQuotaChange":     quotaFulfillService(nil, store),
		"readQuotaChangeReceipt": quotaReceiptService(nil, store)}
	return quota, nil
}

// verifyRoles 在监听前检查两库最小权限角色；任一越权即失败关闭，不代责任域重授角色。
func verifyRoles(ctx context.Context, meterDB, tariffDB *sql.DB) error {
	if err := meterstore.CheckMeterReadRole(ctx, meterDB); err != nil {
		return err
	}
	return tariffstore.CheckTariffReadRole(ctx, tariffDB)
}

func serve(ctx context.Context, cfg Config, h http.Handler) error {
	server := &http.Server{Handler: h, TLSConfig: cfg.TLS, ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: 8 * time.Second, IdleTimeout: 30 * time.Second,
		MaxHeaderBytes: 16 << 10}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Addr)
	if err != nil {
		return specconst.Fail(specconst.CodeMisconfigured, "私有监听不可用", err)
	}
	defer listener.Close()
	stopped := make(chan error, 1)
	go func() { stopped <- server.ServeTLS(listener, "", "") }()
	log.Printf("metering private listener %s", listener.Addr())
	select {
	case err = <-stopped:
		if !errors.Is(err, http.ErrServerClosed) {
			return specconst.Fail(specconst.CodeMisconfigured, "私有监听异常退出", err)
		}
	case <-ctx.Done():
		wait, cancel := context.WithTimeout(context.Background(), shutdownWait)
		defer cancel()
		if server.Shutdown(wait) != nil {
			_ = server.Close()
		}
		<-stopped
	}
	return nil
}
