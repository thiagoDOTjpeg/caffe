package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"caffe/internal/agents"
	c "caffe/internal/contracts"
	"caffe/internal/git"
	"caffe/internal/persistence"
	"caffe/internal/proctree"
	"caffe/internal/runtime"
)

func (s *session) execTask(ctx context.Context, t *c.Task) error {
	switch t.Role {
	case c.RoleResearcher:
		return s.runResearcher(ctx, t)
	case c.RoleDeveloper:
		return s.runDeveloper(ctx, t)
	case c.RoleReviewer:
		return s.runReviewer(ctx, t)
	case c.RoleValidator:
		return s.runValidator(ctx, t)
	}
	return Permanent(fmt.Errorf("task %s has unknown role %q", t.Key, t.Role))
}

func short(id string) string { return strings.ReplaceAll(id, "-", "")[:8] }

func (s *session) runResearcher(ctx context.Context, t *c.Task) error {
	project := s.Cfg.Project.Path
	before, err := s.Git.Status(ctx, project)
	if err != nil {
		return err
	}
	if _, err := s.runAgent(ctx, &agentRun{owner: t, role: c.RoleResearcher, cwd: project, tracked: true}); err != nil {
		return err
	}

	if after, err := s.Git.Status(context.WithoutCancel(ctx), project); err == nil && after != before {
		s.warn(s.run.ID, t.ID, fmt.Sprintf("the project checkout changed while read-only task %s ran; check `git status`", t.Key))
	}
	return nil
}

func (s *session) runDeveloper(ctx context.Context, t *c.Task) error {
	snap := s.sched.Snapshot(t)
	wt := snap.WorktreePath
	if wt == "" {
		base := s.run.Metadata["base_commit"]
		if dep := s.graph.Nearest(t, c.RoleDeveloper); dep != nil {

			if b := s.sched.Snapshot(dep).BranchName; b != "" {
				base = b
			}
		}
		name := filepath.Join(short(s.run.ID), t.Key)
		branch := s.Cfg.Git.BranchPrefix + "/" + short(s.run.ID) + "/" + t.Key
		var err error
		if wt, err = s.Git.CreateWorktree(ctx, name, branch, base); err != nil {
			return Permanent(fmt.Errorf("create worktree: %w", err))
		}
		if err := s.sched.Transition(ctx, t, snap.Status, "worktree created", func(t *c.Task) { t.WorktreePath, t.BranchName = wt, branch }); err != nil {
			return err
		}
		s.event(c.Event{RunID: s.run.ID, TaskID: t.ID, Type: c.EventWorktreeCreated, Payload: map[string]any{"path": wt, "branch": branch, "base": base}})
		snap.BranchName = branch
	}
	lock := s.wtLock(wt)
	lock.Lock()
	defer lock.Unlock()

	return s.withLease(ctx, t, t, wt, func() error {
		ar := &agentRun{owner: t, role: c.RoleDeveloper, cwd: wt, tracked: true}
		ar.data.Branch = snap.BranchName

		ar.data.Interrupted, ar.data.PriorError = snap.Attempts > 1, snap.Error
		if _, err := s.runAgent(ctx, ar); err != nil {
			return err
		}
		return s.collectChanges(ctx, t, wt)
	})
}

func (s *session) diffPath(dev *c.Task) string {
	return filepath.Join(s.RunDir(s.run.ID), dev.Key, "changes.diff")
}

func (s *session) diffBase(ctx context.Context, dev *c.Task, wt string) (string, error) {
	return DiffBase(ctx, s.Git, wt, s.graph, dev, s.run.Metadata["base_commit"],
		func(t *c.Task) string { return s.sched.Snapshot(t).BranchName })
}

func DiffBase(ctx context.Context, gm *git.Manager, worktree string, g *Graph, dev *c.Task, runBase string,
	branchOf func(*c.Task) string) (string, error) {
	if dep := g.Nearest(dev, c.RoleDeveloper); dep != nil {
		if b := branchOf(dep); b != "" {
			return gm.MergeBase(ctx, worktree, "HEAD", b)
		}
	}
	return runBase, nil
}

func (s *session) collectChanges(ctx context.Context, dev *c.Task, wt string) error {
	if _, err := s.Git.CommitAll(ctx, wt, fmt.Sprintf("caffe: %s [%s]", dev.Title, dev.Key)); err != nil {
		return fmt.Errorf("commit worktree: %w", err)
	}
	base, err := s.diffBase(ctx, dev, wt)
	if err != nil {
		return err
	}
	diff, err := s.Git.Diff(ctx, wt, base)
	if err != nil {
		return err
	}
	if strings.TrimSpace(diff) == "" {
		return fmt.Errorf("developer reported completion but the worktree has no changes relative to %s", base)
	}
	path := s.diffPath(dev)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(diff+"\n"), 0o644); err != nil {
		return err
	}
	files, err := s.Git.ChangedFiles(ctx, wt, base)
	if err != nil {
		return err
	}
	s.event(c.Event{RunID: s.run.ID, TaskID: dev.ID, Type: c.EventDiffCollected, Payload: map[string]any{"path": path, "base": base, "files": files}})
	var touched []string
	for _, f := range files {
		if s.Cfg.Protected(f) {
			touched = append(touched, f)
		}
	}
	if len(touched) == 0 {
		s.warnConflicts(ctx, dev)
	}
	if err := s.Store.AddArtifact(ctx, &c.Artifact{RunID: s.run.ID, TaskID: dev.ID, Type: c.ArtifactDiff, Path: path,
		Description: fmt.Sprintf("changes of task %s relative to %s (%d files)", dev.Key, base, len(files))}); err != nil {
		return err
	}
	if len(touched) > 0 {
		return fmt.Errorf("the change modifies protected files (validation.protected_paths): %s; restore them with `git checkout %s -- %s`",
			strings.Join(touched, ", "), base, strings.Join(touched, " "))
	}
	return nil
}

// warnConflicts compares the change just collected with every other developer
// change collected in this run. One lock covers marking and comparing, so of
// two developers finishing together the second always sees the first.
func (s *session) warnConflicts(ctx context.Context, dev *c.Task) {
	s.conflictMu.Lock()
	defer s.conflictMu.Unlock()
	if s.collected == nil {
		s.collected = map[string]bool{}
	}
	s.collected[dev.ID] = true
	mine := s.sched.Snapshot(dev).BranchName
	for _, other := range s.graph.Tasks() {
		snap := s.sched.Snapshot(other)
		if other == dev || other.Role != c.RoleDeveloper || snap.BranchName == "" || !(s.collected[other.ID] || snap.Status == c.TaskCompleted) {
			continue
		}
		files, err := s.Git.MergeTree(ctx, snap.BranchName, mine)
		if err != nil || len(files) == 0 {
			continue
		}
		key := min(dev.Key, other.Key) + "|" + max(dev.Key, other.Key) + "|" + strings.Join(files, ",")
		seen := s.conflicts[key]
		s.conflicts[key] = true
		if !seen {
			s.warn(s.run.ID, dev.ID, fmt.Sprintf("the branches of %s and %s conflict on %s; only one of them can be merged as is",
				other.Key, dev.Key, strings.Join(files, ", ")))
		}
	}
}

func (s *session) runReviewer(ctx context.Context, t *c.Task) error {
	dev := s.graph.Nearest(t, c.RoleDeveloper)
	if dev == nil {
		ar := &agentRun{owner: t, role: c.RoleReviewer, cwd: s.Cfg.Project.Path, tracked: true}
		ar.data.ReviewedCriteria = t.AcceptanceCriteria
		rep, err := s.runAgent(ctx, ar)
		if err != nil {
			return err
		}
		if !*rep.Approved {
			return Permanent(fmt.Errorf("review rejected: %s", rep.Summary))
		}
		return nil
	}
	wt := s.sched.Snapshot(dev).WorktreePath
	lock := s.wtLock(wt)
	for round := 0; ; round++ {

		var rep *c.Report
		err := s.withLease(ctx, t, dev, wt, func() (err error) {
			rep, err = s.reviewOnce(ctx, t, dev, wt)
			return err
		})
		if err != nil {
			return err
		}
		if *rep.Approved {
			return nil
		}
		s.say("%-16s review rejected with %d findings (round %d)", t.Key, len(rep.Findings), round+1)
		if round >= s.Cfg.Orchestration.MaxReviewRounds {
			return Permanent(fmt.Errorf("changes of task %s still rejected after %d correction rounds: %s", dev.Key, round, rep.Summary))
		}
		err = s.withLease(ctx, t, dev, wt, func() error { return s.correct(ctx, dev, wt, rep.Findings, lock.Lock, lock.Unlock) })
		if err != nil {
			return Permanent(fmt.Errorf("correction of task %s failed: %w", dev.Key, err))
		}
	}
}

func (s *session) reviewOnce(ctx context.Context, t, dev *c.Task, wt string) (*c.Report, error) {
	lock := s.wtLock(wt)

	lock.Lock()
	err := s.collectChanges(ctx, dev, wt)
	lock.Unlock()
	if err != nil {
		return nil, err
	}
	lock.RLock()
	defer lock.RUnlock()
	base, err := s.diffBase(ctx, dev, wt)
	if err != nil {
		return nil, err
	}
	ar := &agentRun{owner: t, role: c.RoleReviewer, cwd: wt, tracked: true}
	ar.data.DiffPath, ar.data.BaseCommit, ar.data.ReviewedCriteria = s.diffPath(dev), base, dev.AcceptanceCriteria
	rep, err := s.runAgent(ctx, ar)

	if dirty, derr := s.Git.IsDirty(context.WithoutCancel(ctx), wt); derr == nil && dirty {
		s.warn(s.run.ID, t.ID, fmt.Sprintf("reviewer %s modified the worktree it was reviewing; the changes were discarded", t.Key))
		if rerr := s.Git.Restore(context.WithoutCancel(ctx), wt); rerr != nil {
			return nil, errors.Join(err, rerr)
		}
	}
	return rep, err
}

func (s *session) correct(ctx context.Context, dev *c.Task, wt string, findings []c.Finding, lock, unlock func()) error {
	db := context.WithoutCancel(ctx)
	if err := s.sched.Transition(db, dev, c.TaskReviewing, "review rejected, correcting", func(t *c.Task) { t.Attempts++ }); err != nil {
		return err
	}
	lock()
	if before, err := os.ReadFile(s.diffPath(dev)); err == nil {
		s.seenDiff(dev, before)
	}
	ar := &agentRun{owner: dev, role: c.RoleDeveloper, cwd: wt}
	ar.data.Branch, ar.data.Findings = s.sched.Snapshot(dev).BranchName, findings
	_, err := s.runAgent(ctx, ar)
	if err == nil {
		err = s.collectChanges(ctx, dev, wt)
	}
	if err == nil {
		if after, rerr := os.ReadFile(s.diffPath(dev)); rerr == nil && s.seenDiff(dev, after) {
			err = errors.New("no progress: the correction left the change identical to an earlier round")
		}
	}
	unlock()
	switch {
	case err == nil:
		return s.sched.Transition(db, dev, c.TaskCompleted, "corrected", nil)
	case ctx.Err() != nil:
		return errors.Join(err, s.sched.Transition(db, dev, c.TaskCancelled, "run stopped during correction", nil))
	default:
		return errors.Join(err, s.sched.Transition(db, dev, c.TaskFailed, "correction failed: "+err.Error(), nil))
	}
}

// seenDiff records a state of a developer task's change and reports whether
// that exact state was already seen in this run.
func (s *session) seenDiff(dev *c.Task, diff []byte) bool {
	h := sha256.Sum256(diff)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.diffs == nil {
		s.diffs = map[string]map[[32]byte]bool{}
	}
	if s.diffs[dev.ID] == nil {
		s.diffs[dev.ID] = map[[32]byte]bool{}
	}
	seen := s.diffs[dev.ID][h]
	s.diffs[dev.ID][h] = true
	return seen
}

func (s *session) runValidator(ctx context.Context, t *c.Task) error {
	cwd := s.Cfg.Project.Path
	dev := s.graph.Nearest(t, c.RoleDeveloper)
	if dev != nil {
		if wt := s.sched.Snapshot(dev).WorktreePath; wt != "" {
			cwd = wt
		} else {
			dev = nil
		}
	}
	lock := s.wtLock(cwd)
	if len(s.Cfg.Validation.Commands) == 0 {
		lock.RLock()
		defer lock.RUnlock()
		_, err := s.runAgent(ctx, &agentRun{owner: t, role: c.RoleValidator, cwd: cwd, tracked: true})
		return err
	}
	for round := 0; ; round++ {
		lock.RLock()
		failures, err := s.runCommands(ctx, t, cwd, round)
		lock.RUnlock()
		if err != nil || len(failures) == 0 {
			return err
		}
		failed := fmt.Errorf("validation failed: %d of %d commands exited non-zero", len(failures), len(s.Cfg.Validation.Commands))
		if dev == nil {
			return Permanent(failed)
		}
		if round >= s.Cfg.Orchestration.MaxValidationRounds {
			return Permanent(fmt.Errorf("%w after %d correction rounds of task %s", failed, round, dev.Key))
		}
		s.say("%-16s %v, correcting %s (round %d)", t.Key, failed, dev.Key, round+1)
		err = s.withLease(ctx, t, dev, cwd, func() error { return s.correct(ctx, dev, cwd, failures, lock.Lock, lock.Unlock) })
		if err != nil {
			return Permanent(fmt.Errorf("correction of task %s failed: %w", dev.Key, err))
		}
	}
}

func (s *session) runCommands(ctx context.Context, t *c.Task, cwd string, round int) ([]c.Finding, error) {
	db := context.WithoutCancel(ctx)
	if err := s.sched.Transition(ctx, t, c.TaskRunning, "running validation commands", nil); err != nil {
		return nil, err
	}
	attempt := s.sched.Snapshot(t).Attempts
	name := fmt.Sprintf("attempt-%d", attempt)
	if round > 0 {
		name += fmt.Sprintf("-round-%d", round+1)
	}
	dir := filepath.Join(s.RunDir(s.run.ID), t.Key, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	rep := c.Report{Status: "completed"}
	var failures []c.Finding
	for i, line := range s.Cfg.Validation.Commands {
		argv := strings.Fields(line)
		ex := &c.Execution{ID: uuid.NewString(), TaskID: t.ID, Attempt: attempt, Status: c.ExecRunning, Prompt: line, StartedAt: persistence.Now()}
		if err := s.Store.SaveExecution(ctx, ex); err != nil {
			return nil, err
		}
		logPath := filepath.Join(dir, fmt.Sprintf("command-%d.log", i+1))
		code, runErr := runCommand(ctx, s.Cfg.Validation.Timeout, cwd, argv, logPath)
		now := persistence.Now()
		ex.ExitCode, ex.CompletedAt, ex.Status = &code, &now, c.ExecCompleted
		ex.Output = runtime.Redact(fileTail(logPath, 2000))
		if runErr != nil || code != 0 {
			ex.Status = c.ExecFailed
			if runErr != nil {
				ex.Error = runErr.Error()
			}
			failures = append(failures, c.Finding{Severity: "high", Description: fmt.Sprintf(
				"validation command `%s` exited %d (run by the orchestrator, not a claim). Last output:\n\n```\n%s\n```",
				line, code, strings.TrimSpace(ex.Output))})
		}
		if ctx.Err() != nil {
			ex.Status = c.ExecCancelled
		}
		if err := s.Store.SaveExecution(db, ex); err != nil {
			return nil, err
		}
		if err := s.Store.AddArtifact(db, &c.Artifact{RunID: s.run.ID, TaskID: t.ID, Type: c.ArtifactTestResult, Path: logPath,
			Description: fmt.Sprintf("`%s` exit code %d", line, code)}); err != nil {
			return nil, err
		}
		s.event(c.Event{RunID: s.run.ID, TaskID: t.ID, Type: c.EventValidationCommand, Payload: map[string]any{
			"execution_id": ex.ID, "command": line, "exit_code": code, "duration_ms": now.Sub(ex.StartedAt).Milliseconds()}})
		s.say("%-16s `%s` → exit %d", t.Key, line, code)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		rep.Tests = append(rep.Tests, c.CommandRun{Command: line, ExitCode: code, Summary: ex.Error})
	}
	rep.Summary = fmt.Sprintf("%d of %d validation commands passed (executed by the orchestrator in %s)", len(rep.Tests)-len(failures), len(rep.Tests), cwd)
	if len(failures) > 0 {
		rep.Status = "failed"
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return nil, err
	}
	reportPath := filepath.Join(dir, "report.json")
	if err := os.WriteFile(reportPath, data, 0o644); err != nil {
		return nil, err
	}
	if err := s.Store.AddArtifact(db, &c.Artifact{RunID: s.run.ID, TaskID: t.ID, Type: c.ArtifactReport, Path: reportPath, Description: "validation result"}); err != nil {
		return nil, err
	}
	return failures, nil
}

func runCommand(ctx context.Context, timeout time.Duration, dir string, argv []string, logPath string) (int, error) {
	out, err := os.Create(logPath)
	if err != nil {
		return -1, err
	}
	defer out.Close()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = 5 * time.Second

	tree, err := proctree.Start(cmd)
	if err == nil {
		err = cmd.Wait()
		tree.Kill()
	}

	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return -1, fmt.Errorf("timed out after %s", timeout)
	case ctx.Err() != nil:
		return -1, fmt.Errorf("cancelled: %w", ctx.Err())
	}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exitErr):
		return exitErr.ExitCode(), nil
	default:
		return -1, err
	}
}

func fileTail(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > n {
		if _, err := f.Seek(-n, 2); err != nil {
			return ""
		}
	}
	buf := make([]byte, n)
	read, _ := f.Read(buf)
	return strings.ToValidUTF8(string(buf[:read]), "")
}

type agentRun struct {
	owner *c.Task
	role  c.Role
	cwd   string
	data  agents.PromptData

	tracked bool
}

func (s *session) runAgent(ctx context.Context, ar *agentRun) (*c.Report, error) {
	db := context.WithoutCancel(ctx)
	owner := s.sched.Snapshot(ar.owner)
	spec := s.Cfg.Agent(ar.role)
	log := s.Log.With().Str("run_id", s.run.ID).Str("task_id", owner.ID).Str("task", owner.Key).Logger()

	ex, agent, attach := s.reattach(ctx, ar)
	if ex == nil {
		ex = &c.Execution{ID: uuid.NewString(), TaskID: owner.ID, Attempt: owner.Attempts, StartedAt: persistence.Now()}
		agent = &c.Agent{ID: uuid.NewString(), RunID: s.run.ID, Kind: spec.Kind, Role: ar.role, Status: "starting", Metadata: map[string]string{}}
	}
	dir := filepath.Join(s.RunDir(s.run.ID), owner.Key, short(ex.ID))
	ex.Status, ex.Prompt, ex.CompletedAt, ex.Error = c.ExecRunning, filepath.Join(dir, "prompt.md"), nil, ""

	req := agents.Request{ExecutionID: ex.ID, Role: ar.role, Kind: spec.Kind, Args: spec.Args, Cwd: ar.cwd, Dir: dir, Attach: attach}
	if attach == nil {
		d := ar.data
		d.UserRequest, d.ProjectPath, d.Cwd = s.run.UserRequest, s.Cfg.Project.Path, ar.cwd
		d.ReportPath = agents.ReportPath(ar.cwd, ex.ID)
		d.TaskKey, d.Title, d.Description, d.Criteria = owner.Key, owner.Title, owner.Description, owner.AcceptanceCriteria
		d.Upstream = s.upstream(ctx, ar.owner)
		d.Protected = s.Cfg.Validation.ProtectedPaths
		prompt, err := agents.Render(ar.role, d)
		if err != nil {
			return nil, Permanent(err)
		}
		req.Prompt = prompt
	}
	if err := s.Store.SaveExecution(ctx, ex); err != nil {
		return nil, err
	}

	markRunning := func() {
		if !ar.tracked {
			return
		}
		if st := s.sched.Snapshot(ar.owner).Status; st == c.TaskAssigned || st == c.TaskBlocked {
			if err := s.sched.Transition(db, ar.owner, c.TaskRunning, "agent "+agent.Name, func(t *c.Task) { t.AssignedAgentID = agent.ID }); err != nil {
				log.Error().Err(err).Msg("could not mark task running")
			}
		}
	}
	req.OnSession = func(sess agents.Session) {
		now := persistence.Now()
		agent.Name, agent.WorkspaceID, agent.PaneID, agent.RuntimeSessionID = sess.Name, sess.WorkspaceID, sess.PaneID, sess.TerminalID
		agent.Status, agent.CurrentTaskID, agent.LastHeartbeat = "running", owner.ID, &now
		ex.AgentID = agent.ID

		if err := errors.Join(s.Store.SaveAgent(db, agent), s.Store.SaveExecution(db, ex)); err != nil {
			log.Error().Err(err).Str("agent", sess.Name).Msg("could not persist agent session")
		}
		markRunning()
	}
	req.OnBlocked = func(blocked bool) {
		if blocked {
			s.say("%-16s agent %s is waiting for a human — attach with: %s", owner.Key, agent.Name, s.attachHint(agent.Name))
		}
		s.event(c.Event{RunID: s.run.ID, TaskID: owner.ID, AgentID: agent.ID, Type: c.EventAgentBlocked, Payload: map[string]any{"blocked": blocked, "agent": agent.Name}})
		if !ar.tracked {
			return
		}
		to, reason := c.TaskRunning, "agent resumed"
		if blocked {
			to, reason = c.TaskBlocked, "agent "+agent.Name+" is waiting for human input: "+s.attachHint(agent.Name)
		}
		if st := s.sched.Snapshot(ar.owner).Status; st != to && CanTransition(st, to) {
			if err := s.sched.Transition(db, ar.owner, to, reason, nil); err != nil {
				log.Error().Err(err).Msg("could not record blocked state")
			}
		}
	}
	if attach != nil {
		markRunning()
	}

	res, err := s.Agents.Execute(ctx, req)

	now := persistence.Now()
	ex.CompletedAt = &now
	if agent.Name != "" {
		agent.Status, agent.CurrentTaskID, agent.LastHeartbeat = "stopped", "", &now
		if serr := s.Store.SaveAgent(db, agent); serr != nil {
			log.Error().Err(serr).Msg("could not persist agent state")
		}
	}
	if res != nil && res.OutputPath != "" {
		ex.Output = fileTail(res.OutputPath, 2000)
		if aerr := s.Store.AddArtifact(db, &c.Artifact{RunID: s.run.ID, TaskID: owner.ID, Type: c.ArtifactLog, Path: res.OutputPath,
			Description: fmt.Sprintf("terminal output of %s agent %s", ar.role, agent.Name)}); aerr != nil {
			log.Error().Err(aerr).Msg("could not record output artifact")
		}
	}
	if errors.Is(err, agents.ErrNoReport) && res != nil && res.OutputPath != "" {

		err = fmt.Errorf("%w; its last screen is in %s", err, res.OutputPath)
	}
	var report *c.Report
	if err == nil {
		if aerr := s.Store.AddArtifact(db, &c.Artifact{RunID: s.run.ID, TaskID: owner.ID, Type: c.ArtifactReport, Path: res.ReportPath,
			Description: fmt.Sprintf("%s report (%s agent %s)", ar.role, spec.Kind, agent.Name)}); aerr != nil {
			err = aerr
		}
	}
	if err == nil {
		if report, err = c.ParseReport(ar.role, res.Report); err == nil && report.Status == "failed" {
			err = fmt.Errorf("agent reported failure: %s", report.Summary)
		}
		if err == nil && ar.role == c.RoleReviewer {
			err = report.JudgeCriteria(ar.data.ReviewedCriteria)
		}
	}
	switch {
	case err == nil:
		ex.Status = c.ExecCompleted
	case ctx.Err() != nil:
		ex.Status, ex.Error = c.ExecCancelled, err.Error()
	default:
		ex.Status, ex.Error = c.ExecFailed, err.Error()
	}
	if serr := s.Store.SaveExecution(db, ex); serr != nil {
		return nil, errors.Join(err, serr)
	}
	s.event(c.Event{RunID: s.run.ID, TaskID: owner.ID, AgentID: agent.ID, Type: c.ExecutionEvent(ex.Status), Payload: map[string]any{
		"execution_id": ex.ID, "role": ar.role, "kind": spec.Kind, "attempt": ex.Attempt, "reattached": attach != nil,
		"duration_ms": now.Sub(ex.StartedAt).Milliseconds(), "error": ex.Error}})
	if err != nil {
		return nil, err
	}
	return report, nil
}

func (s *session) attachHint(agent string) string {
	if at, ok := s.RT.(runtime.Attacher); ok {
		if argv, err := at.AttachCommand(agent); err == nil {
			return strings.Join(argv, " ")
		}
	}
	return "open it in the agent runtime (this runtime cannot attach from Caffè)"
}

func (s *session) reattach(ctx context.Context, ar *agentRun) (*c.Execution, *c.Agent, *agents.Session) {
	s.mu.Lock()
	ex := s.resumable[ar.owner.ID]
	delete(s.resumable, ar.owner.ID)
	s.mu.Unlock()
	if ex == nil {
		return nil, nil, nil
	}
	db := context.WithoutCancel(ctx)
	giveUp := func(why string) (*c.Execution, *c.Agent, *agents.Session) {
		now := persistence.Now()
		ex.Status, ex.CompletedAt, ex.Error = c.ExecUnknown, &now, why
		if err := s.Store.SaveExecution(db, ex); err != nil {
			s.Log.Error().Err(err).Str("execution_id", ex.ID).Msg("could not mark execution unknown")
		}
		s.event(c.Event{RunID: s.run.ID, TaskID: ar.owner.ID, Type: c.ExecutionEvent(c.ExecUnknown), Payload: map[string]any{"execution_id": ex.ID, "reason": why}})
		ar.data.Interrupted = true
		if ar.data.PriorError == "" {
			ar.data.PriorError = "the orchestrator was interrupted"
		}
		return nil, nil, nil
	}
	if ex.AgentID == "" {
		return giveUp("interrupted before an agent session was recorded")
	}
	agent, err := s.Store.GetAgent(ctx, ex.AgentID)
	if err != nil {
		return giveUp("agent record not found: " + err.Error())
	}
	_, statusErr := s.RT.GetAgentStatus(ctx, agent.Name)
	_, reportErr := os.Lstat(agents.ReportPath(ar.cwd, ex.ID))
	if statusErr != nil && reportErr != nil {
		return giveUp(fmt.Sprintf("agent %s is gone (%v) and left no report", agent.Name, statusErr))
	}
	s.say("%-16s re-attaching to agent %s from the interrupted run", ar.owner.Key, agent.Name)
	return ex, agent, &agents.Session{Name: agent.Name, Kind: agent.Kind, WorkspaceID: agent.WorkspaceID, PaneID: agent.PaneID, TerminalID: agent.RuntimeSessionID}
}

const maxUpstreamChars = 4000

func (s *session) upstream(ctx context.Context, t *c.Task) []agents.Upstream {
	arts, err := s.Store.ListArtifacts(ctx, s.run.ID)
	if err != nil {
		s.Log.Warn().Err(err).Msg("could not load upstream reports")
		return nil
	}
	latest := map[string]string{}
	for _, a := range arts {
		if a.Type == c.ArtifactReport && a.TaskID != "" {
			latest[a.TaskID] = a.Path
		}
	}
	var out []agents.Upstream
	for _, dep := range s.graph.Deps(t) {
		path := latest[dep.ID]
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var rep c.Report
		if json.Unmarshal(data, &rep) != nil {
			continue
		}
		var b strings.Builder
		b.WriteString(rep.Summary)
		if rep.Recommendation != "" {
			b.WriteString("\n\nRecommendation: " + rep.Recommendation)
		}
		if len(rep.RelevantFiles) > 0 {
			b.WriteString("\n\nRelevant files: " + strings.Join(rep.RelevantFiles, ", "))
		}
		for _, r := range rep.Risks {
			b.WriteString("\nRisk: " + r)
		}
		for _, f := range rep.Findings {
			b.WriteString(fmt.Sprintf("\nFinding [%s] %s:%d %s", f.Severity, f.File, f.Line, f.Description))
		}
		for _, l := range rep.Limitations {
			b.WriteString("\nLimitation: " + l)
		}
		summary := b.String()
		if len(summary) > maxUpstreamChars {
			summary = strings.ToValidUTF8(summary[:maxUpstreamChars], "") + "… (truncated, see the full report)"
		}
		out = append(out, agents.Upstream{Key: dep.Key, Role: dep.Role, Summary: summary, ReportPath: path})
	}
	return out
}
