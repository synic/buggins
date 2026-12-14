package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	"github.com/bwmarrin/discordgo"
	"go.uber.org/fx"
	"google.golang.org/grpc"

	"github.com/synic/buggins/internal/ipc/v1"
	"github.com/synic/buggins/internal/mod"
	"github.com/synic/buggins/internal/mod/featured"
	"github.com/synic/buggins/internal/mod/inatlookup"
	"github.com/synic/buggins/internal/mod/inatobs"
	"github.com/synic/buggins/internal/mod/thisthat"
	"github.com/synic/buggins/internal/store"
)

var (
	logger = slog.Default()
)

func providers(databaseUrl string) fx.Option {
	return fx.Options(
		fx.Provide(newLogger),
		fx.Provide(newDatabase(databaseUrl)),
		fx.Provide(featured.Provider),
		fx.Provide(inatobs.Provider),
		fx.Provide(inatlookup.Provider),
		fx.Provide(thisthat.Provider),
		fx.Provide(mod.Provider),
	)
}

func newLogger() *slog.Logger {
	return logger
}

type discordSessionParams struct {
	fx.In

	LC      fx.Lifecycle
	Manager *mod.ModuleManager
	DB      *store.Queries
}

func newDiscordSession(
	token string,
) func(params discordSessionParams) (*discordgo.Session, error) {
	return func(params discordSessionParams) (*discordgo.Session, error) {
		discord, err := discordgo.New(fmt.Sprintf("Bot %s", token))

		if err != nil {
			return nil, err
		}

		params.LC.Append(fx.Hook{
			OnStart: func(ctx context.Context) error {
				discord.AddHandler(func(d *discordgo.Session, r *discordgo.Ready) {
					logger.Info("User connected to discord!", "user", r.User.Username)
				})

				for _, module := range params.Manager.Modules() {
					if err := module.Start(ctx, discord, params.DB); err != nil {
						return fmt.Errorf("failed to start module %s: %w", module.Name(), err)
					}
				}

				if err := discord.Open(); err != nil {
					return err
				}

				logger.Info("started discord bot")

				return nil
			},
			OnStop: func(ctx context.Context) error {
				logger.Info("stopping modules...")
				for _, module := range params.Manager.Modules() {
					if err := module.Stop(ctx); err != nil {
						logger.Error("error stopping module", "module", module.Name(), "err", err)
					}
				}

				logger.Info("closing discord connection...")
				if err := discord.Close(); err != nil {
					return err
				}

				return nil
			},
		})

		return discord, nil
	}
}

func newDatabase(databaseUrl string) func() (*store.Queries, error) {
	return func() (*store.Queries, error) {
		return store.Init(databaseUrl)
	}
}

type ipcServiceParams struct {
	fx.In

	LC      fx.Lifecycle
	Manager *mod.ModuleManager
	DB      *store.Queries
	Discord *discordgo.Session
	Logger  *slog.Logger
}

func startIpcService(bind string) func(
	params ipcServiceParams,
) (*ipc.Service, error) {
	return func(params ipcServiceParams) (*ipc.Service, error) {
		var opts []grpc.ServerOption
		service, err := ipc.New(params.Discord, params.DB, params.Manager, logger)
		if err != nil {
			return nil, err
		}

		if err := removeStaleSocket(bind); err != nil {
			return nil, err
		}

		lis, err := net.Listen("unix", bind)

		if err != nil {
			return nil, err
		}

		grpcServer := grpc.NewServer(opts...)
		ipc.RegisterIpcServiceServer(grpcServer, service)

		logger.Info("ipc service serving", "bind", bind)

		params.LC.Append(fx.Hook{
			OnStart: func(context.Context) error {
				go grpcServer.Serve(lis)
				return nil
			},
			OnStop: func(ctx context.Context) error {
				logger.Info("stopping IPC service...")
				grpcServer.Stop()
				lis.Close()
				return nil
			},
		})

		return service, nil
	}
}

// removeStaleSocket removes a leftover unix socket file (e.g. from a process
// that was killed before it could clean up). If something is still listening
// on the socket, an error is returned instead.
func removeStaleSocket(path string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}

	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		conn.Close()
		return fmt.Errorf("ipc socket %s is in use by another process", path)
	}

	logger.Info("removing stale ipc socket", "path", path)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("unable to remove stale ipc socket %s: %w", path, err)
	}

	return nil
}

func provideIpcService(bind string) fx.Option {
	if bind == "" {
		return fx.Options()
	}

	return fx.Options(
		fx.Provide(startIpcService(bind)),
		fx.Invoke(func(*ipc.Service) {}),
	)
}
