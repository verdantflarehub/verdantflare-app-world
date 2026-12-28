package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/verdantflarehub/verdantflare-app-world/internal/buildinfo"
	"github.com/verdantflarehub/verdantflare-app-world/internal/dashboard"
	"github.com/verdantflarehub/verdantflare-app-world/internal/mcpregistration"
	"github.com/verdantflarehub/verdantflare-app-world/internal/world"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "world-mcp-server failed: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: world-mcp-server serve|migrate|export-jobs|import-jobs|verify-migration")
	}
	switch args[0] {
	case "migrate":
		return runMigrate(ctx)
	case "export-jobs":
		return runExportJobs(ctx, args[1:])
	case "import-jobs":
		return runImportJobs(ctx, args[1:])
	case "verify-migration":
		return runVerifyMigration(args[1:])
	case "serve":
		return runServe(ctx)
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func openDB(ctx context.Context) (*pgxpool.Pool, error) {
	dsn := strings.TrimSpace(os.Getenv("WORLD_MCP_DATABASE_URL"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("WORLD_DATABASE_URL"))
	}
	if dsn == "" {
		return nil, errors.New("WORLD_MCP_DATABASE_URL is required")
	}
	return dialPool(ctx, dsn)
}

func openStageDB(ctx context.Context) (*pgxpool.Pool, error) {
	dsn := strings.TrimSpace(os.Getenv("WORLD_STAGE_DATABASE_URL"))
	if dsn == "" {
		return nil, nil
	}
	return dialPool(ctx, dsn)
}

func dialPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(tctx, dsn)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(tctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func runMigrate(ctx context.Context) error {
	pool, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	return NewPostgresJobStore(pool).Migrate(ctx)
}

func runExportJobs(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("export-jobs", flag.ContinueOnError)
	sourceTable := fs.String("source", "studio.world_reconstruct_jobs", "source table (studio.world_reconstruct_jobs or world_mcp.reconstruct_jobs)")
	outFile := fs.String("out", "", "output manifest json path (default stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pool, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()

	var records []JobRecord
	switch *sourceTable {
	case "world_mcp.reconstruct_jobs":
		records, err = NewPostgresJobStore(pool).ExportAll(ctx)
	case "studio.world_reconstruct_jobs":
		rows, qErr := pool.Query(ctx, `SELECT job_id, organization_id, project_id, route, input_file_ids, prior_revision_id, idempotency_key, input_digest, state, stage, attempt, coalesce(lease_id,''), result_json, coalesce(published_revision_id,''), coalesce(publish_key,''), coalesce(publish_expected,''), updated_at FROM studio.world_reconstruct_jobs ORDER BY job_id ASC`)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var r JobRecord
			if sErr := rows.Scan(&r.JobID, &r.OrganizationID, &r.ProjectID, &r.Route, &r.InputFileIDs, &r.PriorRevisionID, &r.IdempotencyKey, &r.InputDigest, &r.State, &r.Stage, &r.Attempt, &r.LeaseID, &r.ResultJSON, &r.PublishedRevisionID, &r.PublishKey, &r.PublishExpected, &r.UpdatedAt); sErr != nil {
				return sErr
			}
			r.WriteID = "wm-write-" + r.JobID
			r.AuthorityUserID = "00000000-0000-7000-8000-000000000001"
			records = append(records, r)
		}
		err = rows.Err()
	default:
		return fmt.Errorf("unsupported source table %q", *sourceTable)
	}
	if err != nil {
		return err
	}
	manifest := BuildMigrationManifest(records)
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	if *outFile != "" {
		return os.WriteFile(*outFile, data, 0o600)
	}
	_, err = os.Stdout.Write(append(data, '\n'))
	return err
}

func runImportJobs(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("import-jobs", flag.ContinueOnError)
	inFile := fs.String("in", "", "input manifest json path")
	allowInFlight := fs.Bool("allow-in-flight", false, "allow importing manifests with non-zero in-flight count")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *inFile == "" {
		return errors.New("--in manifest file is required")
	}
	raw, err := os.ReadFile(*inFile)
	if err != nil {
		return err
	}
	var manifest MigrationManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	if manifest.InFlight > 0 && !*allowInFlight {
		return fmt.Errorf("refusing to import manifest with %d in-flight jobs; drain first", manifest.InFlight)
	}
	pool, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	store := NewPostgresJobStore(pool)
	if err := store.Migrate(ctx); err != nil {
		return err
	}
	imported, skipped, err := store.ImportIdempotent(ctx, manifest.Records)
	if err != nil {
		return err
	}
	fmt.Printf(`{"imported":%d,"skipped":%d,"total":%d}`+"\n", imported, skipped, len(manifest.Records))
	return nil
}

func runVerifyMigration(args []string) error {
	fs := flag.NewFlagSet("verify-migration", flag.ContinueOnError)
	beforeFile := fs.String("before", "", "before manifest json path")
	afterFile := fs.String("after", "", "after manifest json path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *beforeFile == "" || *afterFile == "" {
		return errors.New("--before and --after are required")
	}
	bRaw, err := os.ReadFile(*beforeFile)
	if err != nil {
		return err
	}
	aRaw, err := os.ReadFile(*afterFile)
	if err != nil {
		return err
	}
	var before, after MigrationManifest
	if err := json.Unmarshal(bRaw, &before); err != nil {
		return err
	}
	if err := json.Unmarshal(aRaw, &after); err != nil {
		return err
	}
	diff := CompareMigrationManifests(before, after)
	out, _ := json.MarshalIndent(diff, "", "  ")
	fmt.Println(string(out))
	if !diff.Equal() {
		return errors.New("migration manifests differ")
	}
	return nil
}

func runServe(ctx context.Context) error {
	pool, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	store := NewPostgresJobStore(pool)
	if err := store.Migrate(ctx); err != nil {
		return err
	}

	serviceToken := os.Getenv("WORLD_MCP_SERVICE_TOKEN")
	projectToken := os.Getenv("WORLD_MCP_PROJECT_SERVICE_TOKEN")
	artifactToken := os.Getenv("WORLD_MCP_ARTIFACT_SERVICE_TOKEN")
	if err := validateIndependentTokens(serviceToken, projectToken, artifactToken); err != nil {
		return err
	}
	projects, err := NewHTTPProjectClient(os.Getenv("PROJECT_SERVICE_URL"), projectToken, os.Getenv("PROJECT_CA_FILE"))
	if err != nil {
		return err
	}
	artifacts, err := NewHTTPArtifactClient(os.Getenv("ARTIFACT_URL"), artifactToken, os.Getenv("ARTIFACT_CA_FILE"))
	if err != nil {
		return err
	}
	sched, err := NewGPUSchedulerClient(os.Getenv("GPU_SCHEDULER_URL"), os.Getenv("GPU_SCHEDULER_TOKEN"), os.Getenv("GPU_SCHEDULER_CA_FILE"))
	if err != nil {
		return err
	}
	mirror, err := NewHTTPWorldMirrorClient(os.Getenv("WORLD_MIRROR_URL"), os.Getenv("WORLD_MIRROR_CA_FILE"))
	if err != nil {
		return err
	}
	cyclesClient, err := NewHTTPWorldMirrorClient(os.Getenv("WORLD_3DGS_URL"), os.Getenv("WORLD_3DGS_CA_FILE"))
	if err != nil {
		return err
	}
	dlssClient, err := NewHTTPWorldMirrorClient(os.Getenv("WORLD_DLSS5_URL"), os.Getenv("WORLD_DLSS5_CA_FILE"))
	if err != nil {
		return err
	}
	captureClient, err := NewHTTPWorldMirrorClient(os.Getenv("WORLD_CAPTURE_URL"), os.Getenv("WORLD_CAPTURE_CA_FILE"))
	if err != nil {
		return err
	}

	dashDir := strings.TrimSpace(os.Getenv("WORLD_MCP_DASHBOARD_DIR"))
	if dashDir == "" {
		dashDir = "/app/dashboard"
	}
	var assets *dashboard.Assets
	if st, statErr := os.Stat(dashDir); statErr == nil && st.IsDir() {
		assets, err = dashboard.LoadForApp(dashDir, "world-mcp", buildinfo.Version)
		if err != nil {
			return err
		}
	}

	opMirrorURL := strings.TrimSpace(os.Getenv("WORLDMIRROR_OPERATOR_MCP_URL"))
	op3dgsURL := strings.TrimSpace(os.Getenv("WORLD3DGS_OPERATOR_MCP_URL"))
	opDlss5URL := strings.TrimSpace(os.Getenv("WORLDDLSS5_OPERATOR_MCP_URL"))
	opCaptureURL := strings.TrimSpace(os.Getenv("WORLDCAPTURE_OPERATOR_MCP_URL"))

	controls := map[string]OperatorControlProxy{}
	registerRouteControl := func(route, explicitURL, fallbackMCPURL, tokenEnv, caEnv string) {
		ctrlURL := strings.TrimSpace(os.Getenv(explicitURL))
		if ctrlURL == "" {
			ctrlURL = strings.TrimSuffix(strings.TrimSpace(fallbackMCPURL), "/mcp")
		}
		tok := strings.TrimSpace(os.Getenv(tokenEnv))
		if ctrlURL == "" || tok == "" {
			return
		}
		cli, cErr := NewHTTPStageControlClient(ctrlURL, tok, os.Getenv(caEnv))
		if cErr != nil {
			fmt.Fprintf(os.Stderr, "world-mcp-server warning: invalid control proxy for %s: %v\n", route, cErr)
			return
		}
		if cli != nil {
			controls[route] = cli
		}
	}
	registerRouteControl("route_a", "WORLD_MIRROR_CONTROL_URL", opMirrorURL, "WORLD_MIRROR_CONTROL_TOKEN", "WORLD_MIRROR_CONTROL_CA_FILE")
	registerRouteControl("route_b", "WORLD_3DGS_CONTROL_URL", op3dgsURL, "WORLD_3DGS_CONTROL_TOKEN", "WORLD_3DGS_CONTROL_CA_FILE")
	registerRouteControl("route_c", "WORLD_DLSS5_CONTROL_URL", opDlss5URL, "WORLD_DLSS5_CONTROL_TOKEN", "WORLD_DLSS5_CONTROL_CA_FILE")
	registerRouteControl("route_d", "WORLD_CAPTURE_CONTROL_URL", opCaptureURL, "WORLD_CAPTURE_CONTROL_TOKEN", "WORLD_CAPTURE_CONTROL_CA_FILE")

	sharedInputsDir := strings.TrimSpace(os.Getenv("WORLD_CAPTURE_SHARED_DIR"))
	if sharedInputsDir == "" {
		if st, sErr := os.Stat("/var/lib/world-capture/inputs"); sErr == nil && st.IsDir() {
			sharedInputsDir = "/var/lib/world-capture/inputs"
		}
	}

	worker := &Worker{
		store:              store,
		projects:           projects,
		artifacts:          artifacts,
		scheduler:          sched,
		mirror:             mirror,
		cycles:             cyclesClient,
		dlss:               dlssClient,
		capture:            captureClient,
		controls:           controls,
		sharedWorkspaceDir: sharedInputsDir,
	}
	stagePool, err := openStageDB(ctx)
	if err != nil {
		return err
	}
	effectiveStagePool := pool
	if stagePool != nil {
		defer stagePool.Close()
		effectiveStagePool = stagePool
	}
	stage, err := stageFromEnv(effectiveStagePool, projects, artifacts)
	if err != nil {
		return err
	}
	replay, err := NewHTTPStageReplayExecutor(os.Getenv("WORLD_STAGE_REPLAY_URL"), os.Getenv("WORLD_STAGE_REPLAY_TOKEN"), os.Getenv("WORLD_STAGE_REPLAY_CA_FILE"),
		opDlss5URL, os.Getenv("WORLD_DLSS5_URL"))
	if err != nil {
		return err
	}
	var replayExec StageReplayExecutor
	if replay != nil {
		replayExec = replay
	}
	replaySched, err := replaySchedulerFromEnv(stage, artifacts)
	if err != nil {
		return err
	}
	srv, err := NewServer(ServerConfig{
		Store:             store,
		Projects:          projects,
		Artifacts:         artifacts,
		Worker:            worker,
		Assets:            assets,
		ServiceToken:      serviceToken,
		FreezeSubmissions: strings.EqualFold(strings.TrimSpace(os.Getenv("WORLD_MCP_FREEZE_SUBMISSIONS")), "true") || os.Getenv("WORLD_MCP_FREEZE_SUBMISSIONS") == "1",
		AutoDispatch:      mirror != nil || cyclesClient != nil || dlssClient != nil || captureClient != nil,
		OperatorMCPURLs: map[string]string{
			"route_a": opMirrorURL,
			"route_b": op3dgsURL,
			"route_c": opDlss5URL,
			"route_d": opCaptureURL,
		},
		Stage:                stage,
		StageReplay:          replayExec,
		StageReplayScheduler: replaySched,
		StageOpenWait:        defaultStageOpenWait,
	})
	if err != nil {
		return err
	}

	health := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if pool.Ping(c) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	localRoutes := localExecutionRoutes(sched, [4]*HTTPWorldMirrorClient{mirror, cyclesClient, dlssClient, captureClient}, stage != nil, localReplayBackend(replay, replaySched))
	bizHandler, err := srv.BusinessHandler(privateHealth(health, serviceToken, localRoutes))
	if err != nil {
		return err
	}
	mcpHandler := srv.MCPHandler()

	addr := strings.TrimSpace(os.Getenv("WORLD_MCP_HTTP_LISTEN"))
	if addr == "" {
		addr = "127.0.0.1:8443"
	}
	mcpAddr := strings.TrimSpace(os.Getenv("WORLD_MCP_LISTEN"))
	advertise := strings.TrimSpace(os.Getenv("WORLD_MCP_ADVERTISE_URL"))
	etcdEndpoints := strings.TrimSpace(os.Getenv("ETCD_ENDPOINTS"))
	cert, key := os.Getenv("WORLD_MCP_TLS_CERT"), os.Getenv("WORLD_MCP_TLS_KEY")
	if (cert == "") != (key == "") {
		return errors.New("both WORLD_MCP_TLS_CERT and WORLD_MCP_TLS_KEY are required")
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); cert == "" && (ip == nil || !ip.IsLoopback()) {
		return errors.New("non-loopback listener requires TLS")
	}
	if err := mcpregistration.ValidateListener(addr, mcpAddr, advertise, etcdEndpoints, cert != ""); err != nil {
		return err
	}

	var tlsCfg *tls.Config
	if cert != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return errors.New("invalid TLS keypair")
		}
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
	}

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           mcpregistration.BusinessHandler(bizHandler),
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer ln.Close()

	done := make(chan error, 2)
	serve := func(s *http.Server, l net.Listener) {
		if cert != "" {
			done <- s.ServeTLS(l, "", "")
		} else {
			done <- s.Serve(l)
		}
	}
	go serve(httpSrv, ln)
	defer httpSrv.Close()

	var mcpSrv *http.Server
	if mcpAddr != "" {
		mcpLn, err := net.Listen("tcp", mcpAddr)
		if err != nil {
			return err
		}
		defer mcpLn.Close()
		mcpSrv = &http.Server{
			Addr:              mcpAddr,
			Handler:           mcpregistration.MCPHandler(mcpHandler, health),
			TLSConfig:         tlsCfg,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      5 * time.Minute,
			IdleTimeout:       time.Minute,
			MaxHeaderBytes:    16 << 10,
		}
		go serve(mcpSrv, mcpLn)
		defer mcpSrv.Close()
	}

	if stage != nil {
		go stage.Run(ctx, time.Second)
	}
	if replaySched != nil {
		go replaySched.Run(ctx, 5*time.Second)
	}

	regTools := make([]mcpregistration.ToolDefinition, 0, 15)
	for _, t := range world.WorldMCPTools() {
		regTools = append(regTools, mcpregistration.ToolDefinition{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	instID := strings.TrimSpace(os.Getenv("WORLD_MCP_INSTALLATION_ID"))
	pub, err := mcpregistration.StartWithIdentity(ctx, "world-mcp", "world-mcp", instID, advertise, etcdEndpoints, buildinfo.Version, regTools)
	if err != nil {
		return err
	}
	if pub != nil {
		defer pub.Close()
	}

	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := httpSrv.Shutdown(sctx)
		if mcpSrv != nil {
			err = errors.Join(err, mcpSrv.Shutdown(sctx))
		}
		return err
	}
}
