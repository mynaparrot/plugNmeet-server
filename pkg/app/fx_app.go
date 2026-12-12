package app

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/goccy/go-yaml"
	lkLogger "github.com/livekit/protocol/logger"
	"github.com/mynaparrot/plugnmeet-protocol/hooks"
	"github.com/mynaparrot/plugnmeet-protocol/logging"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/mynaparrot/plugnmeet-server/pkg/controllers"
	"github.com/mynaparrot/plugnmeet-server/pkg/helpers"
	"github.com/mynaparrot/plugnmeet-server/pkg/models"
	dbservice "github.com/mynaparrot/plugnmeet-server/pkg/services/db"
	livekitservice "github.com/mynaparrot/plugnmeet-server/pkg/services/livekit"
	natsservice "github.com/mynaparrot/plugnmeet-server/pkg/services/nats"
	redisservice "github.com/mynaparrot/plugnmeet-server/pkg/services/redis"
	turnservice "github.com/mynaparrot/plugnmeet-server/pkg/services/turn"
	"github.com/sirupsen/logrus"
	"go.uber.org/fx"
)

// provideAppConfig reads the config file and initializes the AppConfig.
func provideAppConfig(configFile string, port *int) (*config.AppConfig, error) {
	yamlFile, err := os.ReadFile(configFile)
	if err != nil {
		logrus.WithError(err).Errorf("failed to read config file %s", configFile)
		return nil, fmt.Errorf("failed to read config file %s: %w", configFile, err)
	}

	var appCnf config.AppConfig
	if err := yaml.Unmarshal(yamlFile, &appCnf); err != nil {
		logrus.WithError(err).Errorf("failed to unmarshal config file %s", configFile)
		return nil, fmt.Errorf("failed to unmarshal config file %s: %w", configFile, err)
	}

	wd, err := os.Getwd()
	if err != nil {
		logrus.WithError(err).Error("failed to get current working directory")
		return nil, fmt.Errorf("failed to get current working directory: %w", err)
	}
	appCnf.RootWorkingDir = wd

	if port != nil && *port > 0 {
		// override the port
		appCnf.Client.Port = *port
	}

	// Initialize the configuration, setting default values and creating necessary directories.
	initializedAppCnf, err := config.InitAppConfig(&appCnf)
	if err != nil {
		logrus.WithError(err).Error("failed to initialize config")
		return nil, fmt.Errorf("failed to initialize config: %w", err)
	}

	return initializedAppCnf, nil
}

// provideLogger initializes the application logger and livekit protocol logger.
func provideLogger(appCnf *config.AppConfig) (*logrus.Logger, error) {
	logger, err := logging.NewLogger(&appCnf.LogSettings)
	if err != nil {
		logrus.WithError(err).Error("failed to setup logger")
		return nil, fmt.Errorf("failed to setup logger: %w", err)
	}

	// to avoid pion logs
	logConf := &lkLogger.Config{
		Level: "warn",
	}
	lkLogger.InitFromConfig(logConf, "pnm")

	return logger, nil
}

// ExecuteBootstrapTasks runs essential setup tasks that depend on core components
// like the application context, configuration, and logger.
// In the future, other pre-start logic can be added here.
func ExecuteBootstrapTasks(lc fx.Lifecycle, ctx context.Context, cancel context.CancelFunc, appCnf *config.AppConfig, logger *logrus.Logger) error {
	if appCnf.Hooks != nil {
		categories := []hooks.Category{
			{Name: hooks.HookNameUpload, Config: appCnf.Hooks.UploadHook},
			{Name: hooks.HookNameDownload, Config: appCnf.Hooks.DownloadHook},
			{Name: hooks.HookNameDelete, Config: appCnf.Hooks.DeleteHook},
			{Name: hooks.HookNameResumableUpload, Config: appCnf.Hooks.ResumableUploadHook},
			{Name: hooks.HookNameRoomEnd, Config: appCnf.Hooks.RoomEndHook},
			{Name: hooks.HookNameExternalUrl, Config: appCnf.Hooks.ExternalUrlHook},
		}
		err := appCnf.Hooks.Initialize(ctx, hooks.InitOptions{
			RootWorkingDir: appCnf.RootWorkingDir,
			DefaultTimeout: 5 * time.Minute,
			Logger:         logger,
			Downloader:     config.NewGrabDownloader(),
		}, categories...)
		if err != nil {
			logger.WithError(err).Error("failed to initialize hooks")
			return err
		}
	}

	lc.Append(fx.Hook{
		OnStop: func(_ context.Context) error {
			logger.Warn("Shutting down application...")
			cancel()
			return nil
		},
	})
	return nil
}

var BootstrapModule = fx.Module("bootstrap",
	fx.Provide(provideAppConfig, config.NewInsightsAppConfig, provideLogger),
	fx.Invoke(ExecuteBootstrapTasks),
)

var ServiceModule = fx.Module("services",
	fx.Provide(
		dbservice.New,
		redisservice.New,
		natsservice.New,
		livekitservice.New,
		turnservice.New,
	),
	fx.Invoke((*dbservice.DatabaseService).AutoMigrate, (*natsservice.NatsService).Initialized),
)

var HelperModule = fx.Module("helpers",
	fx.Provide(
		helpers.NewWebhookNotifier,
	),
	fx.Invoke((*helpers.WebhookNotifier).SubscribeToCleanup),
)

// wireCircularModels is a dedicated Invoke function for wiring circular model dependencies.
func wireCircularModels(rm *models.RoomModel, bm *models.BreakoutRoomModel, um *models.UserModel, natsModel *models.NatsModel, analyticsModel *models.AnalyticsModel, artifactModel *models.ArtifactModel, pollModel *models.PollModel, aiAgentModel *models.AIAgentModel, insightsModel *models.InsightsModel) {
	rm.SetBreakoutRoomModel(bm)
	um.SetBreakoutRoomModel(bm)
	natsModel.SetBreakoutRoomModel(bm)
	analyticsModel.SetArtifactModel(artifactModel)
	pollModel.SetAIAgentModel(aiAgentModel)
	aiAgentModel.SetRoomModel(rm)
	aiAgentModel.SetBreakoutRoomModel(bm)
	aiAgentModel.SetArtifactModel(artifactModel)
	insightsModel.SetAIAgentModel(aiAgentModel)
}

var ModelModule = fx.Module("models",
	fx.Provide(
		models.NewAnalyticsModel,
		models.NewArtifactModel,
		models.NewAuthModel,
		models.NewInsightsModel,
		models.NewAIAgentModel,
		models.NewBBBApiWrapperModel,
		models.NewFileModel,
		models.NewLtiV1Model,
		models.NewNatsModel,
		models.NewPollModel,
		models.NewRecordingModel,
		models.NewRoomModel,
		models.NewBreakoutRoomModel,
		models.NewJanitorModel,
		models.NewUserModel,
		models.NewWebhookModel,
	),
	fx.Invoke(wireCircularModels),
)

var ControllerModule = fx.Module("controllers",
	fx.Provide(
		controllers.NewAnalyticsController,
		controllers.NewArtifactController,
		controllers.NewAuthController,
		controllers.NewBBBController,
		controllers.NewBreakoutRoomController,
		controllers.NewHealthCheckController,
		controllers.NewFileController,
		controllers.NewLtiV1Controller,
		controllers.NewPollsController,
		controllers.NewRecordingController,
		controllers.NewRoomController,
		controllers.NewUserController,
		controllers.NewWebhookController,
		controllers.NewNatsController,
		controllers.NewInsightsController,
		controllers.NewAIAgentController,
	),
)

var ApplicationModule = fx.Module("application",
	BootstrapModule,
	ConnectionModule,
	ServiceModule,
	HelperModule,
	ModelModule,
	ControllerModule,
	fx.Provide(NewRouter, NewApplication),
	fx.Invoke((*Application).RegisterHooks),
)
