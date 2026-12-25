package engine

import (
	"github.com/kuetix/engine/engine/debugger"
	"github.com/kuetix/engine/engine/domain"
	"github.com/kuetix/engine/engine/manager"
	"github.com/kuetix/engine/engine/workflow"
	"github.com/kuetix/logger"
)

//goland:noinspection GoUnusedExportedFunction
func RunWorkflow(env string, options *domain.Options) map[string]*workflow.WorkerResponse {
	environment := domain.NewEnvironment(env, options)

	defer environment.ShutdownEnvironment()

	// Remote debugging is opt-in: it starts only when KUETIX_DEBUG_ADDR is set.
	stop, err := debugger.StartFromEnv()
	if err != nil {
		logger.Errorf("[engine] debugger: %v", err)
		return nil
	}
	defer stop()

	return manager.WorkflowManager(environment)
}
