package deployer

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/secrets"
	"github.com/nogo/herald/internal/ui"
)

// Deployer executes stack deploys.
type Deployer struct {
	Config  *config.Live
	Secrets *secrets.Store
	Logger  *slog.Logger
	DataDir string // path to herald data dir (e.g. /etc/herald); the server repo lives at DataDir/repo
	UI      ui.UI  // optional; nil defaults to ui.Nop()
	// Quadlet performs the root steps of a Quadlet deploy; nil fails Quadlet
	// stacks with a message to install the helper.
	Quadlet QuadletRuntime
	// Native performs the root steps of a native deploy; nil fails native
	// stacks the same way.
	Native NativeRuntime

	// Limiter bounds actual concurrent deployment work, whether a webhook or a
	// sync dispatched it. The daemon sets it; `herald deploy` never runs deploys
	// side by side and leaves it nil, and DeployAsync then runs unbounded.
	Limiter *Limiter

	// State asks the runtime about a stack; status.StackState is the real one.
	// Deploy looks once after the start, when Settle has passed: that is when a
	// crash shows. A nil State skips the look and reports no state.
	State  func(ctx context.Context, stack config.Stack, inst Instance, name string) (up, total int, state string, err error)
	Settle time.Duration

	queues sync.Map // string → *stackQueue
	wg     sync.WaitGroup
}

func (d *Deployer) ui() ui.UI {
	if d.UI != nil {
		return d.UI
	}
	return ui.Nop()
}

// stackQueue serialises the async deploys of one stack: one runs, at most one
// waits.
type stackQueue struct {
	run sync.Mutex // held by the running deploy

	mu      sync.Mutex // guards waiting
	waiting *asyncDeploy
}

// asyncDeploy is one submitted deploy. req is guarded by its queue's mu until
// the deploy starts; result may be read once done is closed.
type asyncDeploy struct {
	req    Request
	done   chan struct{}
	result Result
}

// start takes the waiting deploy off the queue and returns its request.
func (q *stackQueue) start() Request {
	q.mu.Lock()
	defer q.mu.Unlock()
	req := q.waiting.req
	q.waiting = nil
	return req
}

// deployTimeout bounds one deploy, its wait for a free slot included.
const deployTimeout = 10 * time.Minute

// DeployAsync submits a deploy and returns at once; wait blocks for its result.
// Deploys of one stack run one at a time. A deploy that is still waiting for
// its turn takes a further request in: it then deploys the newest version, and
// both callers get its result.
func (d *Deployer) DeployAsync(req Request) (wait func(context.Context) Result) {
	v, _ := d.queues.LoadOrStore(req.Stack, &stackQueue{})
	q := v.(*stackQueue)

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiting != nil {
		d.Logger.Info("deploy already waiting, joining it", "stack", req.Stack)
		// Only an app push names a version, and it may deploy whatever auto_deploy
		// says. A sync must not take that away: the waiting deploy reads the new
		// entry anyway when it starts.
		if q.waiting.req.Trigger != TriggerAppPush || req.Trigger == TriggerAppPush {
			q.waiting.req = req
		}
		return q.waiting.wait
	}
	a := &asyncDeploy{req: req, done: make(chan struct{})}
	q.waiting = a

	d.wg.Go(func() {
		defer close(a.done)
		q.run.Lock()
		defer q.run.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), deployTimeout)
		defer cancel()

		if d.Limiter != nil {
			release, err := d.Limiter.Acquire(ctx)
			if err != nil {
				a.result = notStarted(q.start().Stack, err)
				d.Logger.Info("deploy not started", "stack", req.Stack, "error", err)
				return
			}
			defer release()
		}

		a.result = d.Deploy(ctx, q.start())
	})
	return a.wait
}

// Wait blocks until all in-progress deploys finish.
func (d *Deployer) Wait() {
	d.wg.Wait()
}
