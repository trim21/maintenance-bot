package bot

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/trim21/maintenance-bot/internal/store"
)

const maxWebhookBodyBytes = 5 << 20

type JobTarget struct {
	PR           int
	NewCommit    bool
	DiscoveredAt int64
	CheckOnly    bool
	CheckNames   []string
	HeadSHA      string
}

type CommitTarget struct {
	SHA          string
	DiscoveredAt int64
	CheckNames   []string
}

type Job struct {
	Key                      string
	Repo                     store.Repo
	Targets                  []JobTarget
	CommitTargets            []CommitTarget
	FullRescan               bool
	PreviousDefaultBranchSHA string
	DequeuePR                int
	RequeuePR                int
	RefreshDefaultBranch     bool
	InvalidateConfig         bool
	DiscoveredAt             int64
	InstallationID           int64
	SyncInstallationID       int64
	RemoveInstallationID     int64
	RemoveRepos              []string
}

func (j *Job) UnmarshalJSON(data []byte) error {
	type jobAlias Job
	var decoded jobAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var legacy struct {
		FocusPR     int
		NewCommitPR int
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return err
	}
	*j = Job(decoded)
	if legacy.FocusPR > 0 {
		j.Targets = appendJobTarget(j.Targets, JobTarget{
			PR:           legacy.FocusPR,
			NewCommit:    legacy.NewCommitPR == legacy.FocusPR,
			DiscoveredAt: j.DiscoveredAt,
		})
		return nil
	}
	if legacy.NewCommitPR > 0 {
		return nil
	}
	if !j.FullRescan && len(j.Targets) == 0 && len(j.CommitTargets) == 0 &&
		j.PreviousDefaultBranchSHA == "" && j.DequeuePR == 0 && j.RequeuePR == 0 &&
		j.SyncInstallationID == 0 && j.RemoveInstallationID == 0 && len(j.RemoveRepos) == 0 {
		j.FullRescan = true
	}
	return nil
}

type Dispatcher struct {
	ctx     context.Context
	handler func(context.Context, Job)

	mu      sync.Mutex
	cond    *sync.Cond
	queue   []Job
	pending map[string]bool
	active  map[string]bool
	rerun   map[string]Job
	stopped bool
	wg      sync.WaitGroup
}

func NewDispatcher(ctx context.Context, workers int, handler func(context.Context, Job)) *Dispatcher {
	if workers <= 0 {
		workers = 1
	}
	d := &Dispatcher{
		ctx:     ctx,
		handler: handler,
		pending: make(map[string]bool),
		active:  make(map[string]bool),
		rerun:   make(map[string]Job),
	}
	d.cond = sync.NewCond(&d.mu)
	d.wg.Add(workers)
	for i := 0; i < workers; i++ {
		go d.worker()
	}
	return d
}

func (d *Dispatcher) Enqueue(job Job) {
	if job.Key == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if d.active[job.Key] {
		d.rerun[job.Key] = job
		return
	}
	if d.pending[job.Key] {
		return
	}
	d.pending[job.Key] = true
	d.queue = append(d.queue, job)
	d.cond.Signal()
}

func (d *Dispatcher) worker() {
	defer d.wg.Done()
	for {
		d.mu.Lock()
		for len(d.queue) == 0 && !d.stopped {
			d.cond.Wait()
		}
		if len(d.queue) == 0 && d.stopped {
			d.mu.Unlock()
			return
		}
		job := d.queue[0]
		d.queue = d.queue[1:]
		delete(d.pending, job.Key)
		d.active[job.Key] = true
		d.mu.Unlock()

		d.handler(d.ctx, job)

		d.mu.Lock()
		delete(d.active, job.Key)
		if next, ok := d.rerun[job.Key]; ok {
			delete(d.rerun, job.Key)
			if !d.pending[next.Key] && !d.stopped {
				d.pending[next.Key] = true
				d.queue = append(d.queue, next)
			}
		}
		d.cond.Broadcast()
		d.mu.Unlock()
	}
}

func (d *Dispatcher) Stop() {
	d.mu.Lock()
	d.stopped = true
	d.cond.Broadcast()
	d.mu.Unlock()
	d.wg.Wait()
}

type Server struct {
	cfg        Config
	store      *store.Store
	engine     *Engine
	ctx        context.Context
	cancel     context.CancelFunc
	secret     []byte
	wake       chan struct{}
	workerWG   sync.WaitGroup
	jobHandler func(context.Context, Job) error
}

func NewServer(cfg Config, st *store.Store, engine *Engine) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:    cfg,
		store:  st,
		engine: engine,
		ctx:    ctx,
		cancel: cancel,
		secret: []byte(cfg.WebhookSecret),
		wake:   make(chan struct{}, 1),
	}
	s.jobHandler = s.handleJob
	s.startWorkers(cfg.Concurrency)
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	dash := newDashboard(s.cfg, s.store, s.engine)
	mux.HandleFunc("/webhook", s.handleWebhook)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.handleIndex(w, r, dash)
	})
	mux.HandleFunc("/setup", func(w http.ResponseWriter, r *http.Request) {
		s.handleSetup(w, r, dash)
	})
	mux.HandleFunc("/dashboard/static/style.css", handleStyle)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	if dash != nil {
		dash.register(mux)
	}
	return mux
}

func (s *Server) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.workerWG.Wait()
}

func (s *Server) handleJob(ctx context.Context, job Job) error {
	var err error
	switch {
	case job.SyncInstallationID > 0:
		var repos []store.Repo
		repos, err = s.engine.SyncInstallation(ctx, job.SyncInstallationID)
		if err == nil {
			for _, repo := range repos {
				if enqueueErr := s.enqueueFullRescan(ctx, repo, false); enqueueErr != nil {
					log.Warn().Err(enqueueErr).Str("repo", repo.FullName).Msg("enqueue installation rescan failed")
				}
			}
		}
	case job.RemoveInstallationID > 0:
		err = s.engine.RemoveInstallation(ctx, job.RemoveInstallationID)
	case len(job.RemoveRepos) > 0:
		err = s.engine.RemoveRepos(ctx, job.RemoveRepos)
	case job.DequeuePR > 0:
		err = s.engine.DequeuePR(ctx, &job.Repo, job.DequeuePR)
	case job.RequeuePR > 0:
		err = s.engine.RequeuePR(ctx, &job.Repo, job.RequeuePR)
	default:
		if job.InvalidateConfig && s.engine != nil {
			s.engine.InvalidateConfig(job.Repo.FullName)
		}
		if job.RefreshDefaultBranch {
			if refreshErr := s.engine.RefreshDefaultBranch(ctx, &job.Repo); refreshErr != nil {
				log.Warn().Err(refreshErr).Str("repo", job.Repo.FullName).Msg("refresh default branch failed")
			}
		}
		discoveredAt := time.Now()
		if job.DiscoveredAt > 0 {
			discoveredAt = time.Unix(0, job.DiscoveredAt)
		}
		opts := RescanOptions{
			FullRescan:    job.FullRescan,
			DiscoveredAt:  discoveredAt,
			ConfigBaseSHA: job.PreviousDefaultBranchSHA,
		}
		if !job.InvalidateConfig {
			opts.ConfigBaseSHA = ""
		}
		for _, target := range job.Targets {
			at := discoveredAt
			if target.DiscoveredAt > 0 {
				at = time.Unix(0, target.DiscoveredAt)
			}
			opts.Targets = append(opts.Targets, RescanTarget{
				PR:           target.PR,
				NewCommit:    target.NewCommit,
				DiscoveredAt: at,
				CheckOnly:    target.CheckOnly,
				CheckNames:   target.CheckNames,
				HeadSHA:      target.HeadSHA,
			})
		}
		for _, target := range job.CommitTargets {
			at := discoveredAt
			if target.DiscoveredAt > 0 {
				at = time.Unix(0, target.DiscoveredAt)
			}
			opts.CommitTargets = append(opts.CommitTargets, RescanCommitTarget{
				SHA:          target.SHA,
				DiscoveredAt: at,
				CheckNames:   target.CheckNames,
			})
		}
		err = s.engine.RescanWithOptions(ctx, &job.Repo, opts)
	}
	if err != nil {
		log.Warn().Err(err).
			Str("repo", job.Repo.FullName).
			Int("targets", len(job.Targets)).
			Int("commit_targets", len(job.CommitTargets)).
			Bool("full_rescan", job.FullRescan).
			Int("dequeue_pr", job.DequeuePR).
			Int("requeue_pr", job.RequeuePR).
			Int64("installation_id", job.InstallationID).
			Msg("job failed")
	}
	return err
}
