// Package sandbox запускает недоверенный код студентов в изолированных Docker-контейнерах.
//
// Каждый запуск — новый процесс в остановленном или новом контейнере:
//   - без сети;
//   - корневая ФС только на чтение;
//   - непривилегированный пользователь nobody (65534);
//   - все capabilities сняты, no-new-privileges;
//   - лимиты на память (без swap), CPU, число процессов, размер файлов и открытые файлы;
//   - ограничение по реальному времени и объёму вывода.
//
// Файлы решения лежат в volume рабочего пространства (Workspace), которое живёт одну
// проверку: компиляция и прогоны тестов видят один и тот же каталог /work/box.
// Для дополнительной изоляции ядра можно указать runtime gVisor (runsc).
package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	_ "embed" // Профиль поставляется вместе с бинарником, а не зависит от файлов хоста.
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// Штатный профиль Moby с запретом ptrace и process_vm_* сохраняет остальные
// ограничения Docker; источник и изменения описаны в docs/sandbox-security.md.
//
//go:embed seccomp.json
var seccompProfile string

const (
	// WorkDir — рабочий каталог решения внутри контейнера.
	WorkDir = "/work/box"
	// nobody — пользователь, от имени которого выполняется код.
	nobody = "65534:65534"

	labelKey = "autocheck.sandbox"
	// Небольшой запас компенсирует планирование Docker и старт интерпретатора.
	containerStartupGrace = 300 * time.Millisecond
)

// Значения по умолчанию для RunSpec.
const (
	DefaultPidsLimit     = 64
	DefaultOutputLimit   = 16 << 20 // 16 МБ на stdout и stderr вместе
	DefaultFileSizeLimit = 64 << 20 // 64 МБ на один файл
	DefaultCPUs          = 1.0
	// WorkspaceBytes ограничивает сумму файлов, а не только размер одного файла.
	WorkspaceBytes = 256 << 20
)

// workspacePrefix отличает volume рабочих пространств от остальных volume Docker.
const workspacePrefix = "autocheck-ws-"

// Sandbox запускает контейнеры через Docker Engine API.
type Sandbox struct {
	cli     *client.Client
	runtime string
}

// New подключается к Docker по переменным окружения (DOCKER_HOST и т.п.).
// runtime — OCI runtime контейнеров, например "runsc" для gVisor; пустой — по умолчанию.
func New(runtime string) (*Sandbox, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("create docker client: %w", err)
	}
	return &Sandbox{cli: cli, runtime: runtime}, nil
}

// Close закрывает соединение с Docker.
func (s *Sandbox) Close() error {
	return s.cli.Close()
}

// EnsureImage скачивает образ, если его нет локально.
func (s *Sandbox) EnsureImage(ctx context.Context, image string) error {
	if _, err := s.cli.ImageInspect(ctx, image); err == nil {
		return nil
	}
	resp, err := s.cli.ImagePull(ctx, image, client.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("pull image %s: %w", image, err)
	}
	defer func() { _ = resp.Close() }()
	if err := resp.Wait(ctx); err != nil {
		return fmt.Errorf("pull image %s: %w", image, err)
	}
	return nil
}

// Сроки уборки заведомо больше самой долгой работы: одноразовый контейнер живёт минуты,
// а volume — всю проверку, причём между запусками к нему не подключён ни один контейнер,
// поэтому «не используется» для него не значит «брошен».
const (
	orphanContainerAge = 10 * time.Minute
	orphanVolumeAge    = 2 * time.Hour
)

// Sweep удаляет контейнеры и volume, брошенные упавшим воркером. Таймер запуска живёт в
// воркере, поэтому после его падения решение с вечным sleep никто больше не остановит.
// Работает по метке и возрасту, чтобы не задеть проверки других воркеров на этом хосте.
func (s *Sandbox) Sweep(ctx context.Context) error {
	var errs []error
	filter := client.Filters{}.Add("label", labelKey)
	containers, err := s.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filter})
	if err != nil {
		errs = append(errs, fmt.Errorf("list containers: %w", err))
	} else {
		for _, c := range containers.Items {
			age := orphanContainerAge
			if c.Labels[labelKey] == "workspace" || c.Labels[labelKey] == "tests" {
				age = orphanVolumeAge
			}
			if time.Since(time.Unix(c.Created, 0)) < age {
				continue
			}
			if _, err := s.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
				errs = append(errs, fmt.Errorf("remove container %s: %w", c.ID, err))
			}
		}
	}
	// Фильтр только по имени: Docker сам создаёт volume без меток, если оставшийся
	// контейнер ссылается на уже удалённый workspace, и такой volume иначе не убрать.
	volumes, err := s.cli.VolumeList(ctx, client.VolumeListOptions{Filters: client.Filters{}.Add("name", workspacePrefix)})
	if err != nil {
		errs = append(errs, fmt.Errorf("list volumes: %w", err))
		return errors.Join(errs...)
	}
	for _, v := range volumes.Items {
		if !strings.HasPrefix(v.Name, workspacePrefix) {
			continue
		}
		created, err := time.Parse(time.RFC3339, v.CreatedAt)
		if err != nil || time.Since(created) < orphanVolumeAge {
			continue
		}
		// Без Force: volume, к которому ещё подключён контейнер, Docker удалить не даст.
		if _, err := s.cli.VolumeRemove(ctx, v.Name, client.VolumeRemoveOptions{}); err != nil {
			errs = append(errs, fmt.Errorf("remove volume %s: %w", v.Name, err))
		}
	}
	return errors.Join(errs...)
}

// Workspace — рабочий каталог одной проверки (docker volume).
type Workspace struct {
	sb     *Sandbox
	volume string
	keeper string
	tests  string
	config RunSpec

	mu      sync.Mutex
	pending map[string]file
}

type file struct {
	data []byte
	mode int64
}

// NewWorkspace создаёт рабочее пространство. Его нужно закрыть через Close.
func (s *Sandbox) NewWorkspace(ctx context.Context) (*Workspace, error) {
	name := workspacePrefix + uuid.NewString()
	if _, err := s.cli.VolumeCreate(ctx, client.VolumeCreateOptions{
		Name: name, Labels: map[string]string{labelKey: "workspace"},
		Driver: "local",
		// tmpfs не расходует диск Docker; nosuid закрывает setuid в скомпилированных файлах.
		DriverOpts: map[string]string{
			"type": "tmpfs", "device": "tmpfs",
			"o": fmt.Sprintf("size=%d,nr_inodes=16384,mode=0755,nosuid,nodev", WorkspaceBytes),
		},
	}); err != nil {
		return nil, fmt.Errorf("create workspace volume: %w", err)
	}
	return &Workspace{sb: s, volume: name, pending: map[string]file{}}, nil
}

// AddFile кладёт файл в WorkDir. Файлы копируются перед следующим запуском.
func (w *Workspace) AddFile(name string, data []byte, mode int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending[name] = file{data: data, mode: mode}
}

// Close удаляет рабочее пространство со всеми файлами.
func (w *Workspace) Close(ctx context.Context) error {
	if w.tests != "" {
		if _, err := w.sb.cli.ContainerRemove(ctx, w.tests, client.ContainerRemoveOptions{Force: true}); err != nil {
			return fmt.Errorf("remove test container: %w", err)
		}
		w.tests = ""
	}
	if w.keeper != "" {
		if _, err := w.sb.cli.ContainerRemove(ctx, w.keeper, client.ContainerRemoveOptions{Force: true}); err != nil {
			return fmt.Errorf("remove workspace keeper: %w", err)
		}
		w.keeper = ""
	}
	if _, err := w.sb.cli.VolumeRemove(ctx, w.volume, client.VolumeRemoveOptions{Force: true}); err != nil {
		return fmt.Errorf("remove workspace volume %s: %w", w.volume, err)
	}
	return nil
}

// RunSpec — что и с какими ограничениями запустить.
type RunSpec struct {
	// Restartable сохраняет конфигурацию между тестами одной посылки.
	// Данные меняются только через stdin и AddFile, процессы запускаются заново.
	Restartable bool
	Image       string
	Cmd         []string
	Env         []string
	Stdin       []byte

	// TimeLimit — ограничение реального времени; по его истечении процесс убивается.
	TimeLimit time.Duration
	// MemoryBytes — ограничение памяти (swap запрещён). 0 — без ограничения не допускается.
	MemoryBytes int64
	// CPUs — доля процессорного времени, по умолчанию 1 ядро.
	CPUs float64
	// PidsLimit — максимум процессов и потоков, по умолчанию DefaultPidsLimit.
	PidsLimit int64
	// OutputLimit — сколько байт stdout+stderr сохранить; при превышении процесс убивается.
	OutputLimit int64
	// FileSizeLimit — максимальный размер файла, который может создать процесс.
	FileSizeLimit int64
}

// Result — итог запуска.
type Result struct {
	// Пик приблизительный: Docker stats не видит всплески между опросами.
	PeakMemoryBytes int64
	CPUTime         time.Duration
	ExitCode        int
	Stdout          []byte
	Stderr          []byte
	WallTime        time.Duration
	// TimedOut — процесс убит по TimeLimit.
	TimedOut bool
	// OOMKilled — процесс убит ядром за превышение памяти.
	OOMKilled bool
	// OutputLimitExceeded — вывод превысил OutputLimit, процесс убит.
	OutputLimitExceeded bool
}

// Run последовательно запускает команды в контейнерах рабочего пространства и ждёт завершения.
// Ошибка возвращается только при сбое самой песочницы; поведение программы
// (код возврата, превышения) описывает Result.
func (w *Workspace) Run(ctx context.Context, spec RunSpec) (result Result, runErr error) {
	if spec.TimeLimit <= 0 || spec.MemoryBytes <= 0 {
		return Result{}, errors.New("sandbox: TimeLimit and MemoryBytes are required")
	}
	spec = withDefaults(spec)
	if err := w.keepMounted(ctx, spec.Image); err != nil {
		return Result{}, err
	}

	if spec.Restartable {
		return w.runTest(ctx, spec)
	}
	id, err := w.create(ctx, spec, "run")
	if err != nil {
		return Result{}, err
	}
	// Контейнер удаляется в любом случае, даже если ctx уже отменён.
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, err := w.sb.cli.ContainerRemove(rmCtx, id, client.ContainerRemoveOptions{Force: true}); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("remove sandbox container: %w", err))
		}
	}()

	if err := w.copyPending(ctx, id); err != nil {
		return Result{}, err
	}
	return w.sb.run(ctx, id, spec)
}

// runTest запускает только остановленный контейнер. Между стартами Docker
// освобождает процессы и tmpfs. Образ, команда и лимиты неизменны.
func (w *Workspace) runTest(ctx context.Context, spec RunSpec) (Result, error) {
	config := spec
	config.Stdin = nil
	if w.tests != "" && !reflect.DeepEqual(config, w.config) {
		return Result{}, errors.New("test container configuration changed")
	}
	// Записывать артефакты может только воркер через служебный контейнер.
	if err := w.copyPending(ctx, w.keeper); err != nil {
		return Result{}, err
	}
	if w.tests == "" {
		id, err := w.create(ctx, spec, "tests")
		if err != nil {
			return Result{}, err
		}
		w.tests = id
		config.Cmd = slices.Clone(spec.Cmd)
		config.Env = slices.Clone(spec.Env)
		w.config = config
	}
	return w.sb.run(ctx, w.tests, spec)
}

func withDefaults(spec RunSpec) RunSpec {
	if spec.CPUs <= 0 {
		spec.CPUs = DefaultCPUs
	}
	if spec.PidsLimit <= 0 {
		spec.PidsLimit = DefaultPidsLimit
	}
	if spec.OutputLimit <= 0 {
		spec.OutputLimit = DefaultOutputLimit
	}
	if spec.FileSizeLimit <= 0 {
		spec.FileSizeLimit = DefaultFileSizeLimit
	}
	return spec
}

// keepMounted сохраняет tmpfs между компиляцией и тестами: Docker размонтирует
// local volume после остановки последнего контейнера и иначе потеряет артефакты.
func (w *Workspace) keepMounted(ctx context.Context, image string) error {
	if w.keeper != "" {
		return nil
	}
	id, err := w.create(ctx, withDefaults(RunSpec{
		Image: image, Cmd: []string{"sleep", "2147483647"},
		TimeLimit: orphanVolumeAge, MemoryBytes: 16 << 20, PidsLimit: 4,
	}), "workspace")
	if err != nil {
		return fmt.Errorf("create workspace keeper: %w", err)
	}
	if _, err := w.sb.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		// Незапущенный keeper иначе висит в состоянии Created до плановой уборки:
		// удаляем сразу и с собственным контекстом, ctx мог быть уже отменён.
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, rmErr := w.sb.cli.ContainerRemove(rmCtx, id, client.ContainerRemoveOptions{Force: true}); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("remove workspace keeper: %w", rmErr))
		}
		return fmt.Errorf("start workspace keeper: %w", err)
	}
	w.keeper = id
	return nil
}

func (w *Workspace) create(ctx context.Context, spec RunSpec, label string) (string, error) {
	init := true
	tmpfs := map[string]string{"/tmp": "rw,nosuid,nodev,size=16m"}
	if spec.Restartable {
		// Отдельный tmpfs на каждый старт. Команда передаётся позиционными
		// аргументами, данные и исходники никогда не подставляются в shell.
		tmpfs["/scratch"] = fmt.Sprintf("rw,nosuid,nodev,size=%d,nr_inodes=16384,mode=1777", WorkspaceBytes)
		spec.Cmd = append([]string{"sh", "-ec", `cd /scratch; export HOME=/scratch; ln -s /work/box/* .; exec "$@"`, "run"}, spec.Cmd...)
	}
	resp, err := w.sb.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:           spec.Image,
			Cmd:             spec.Cmd,
			Env:             append([]string{"HOME=" + WorkDir}, spec.Env...),
			User:            nobody,
			WorkingDir:      WorkDir,
			AttachStdin:     true,
			AttachStdout:    true,
			AttachStderr:    true,
			OpenStdin:       true,
			StdinOnce:       true,
			NetworkDisabled: true,
			Labels:          map[string]string{labelKey: label},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:    "none",
			ReadonlyRootfs: true,
			CapDrop:        []string{"ALL"},
			SecurityOpt:    []string{"no-new-privileges", "seccomp=" + seccompProfile},
			// Явный список заменяет defaults Docker: сохраняем proc-маски, а весь
			// CPU sysfs закрываем вместе с thermal_throttle независимо от числа CPU хоста.
			MaskedPaths: []string{
				"/proc/asound", "/proc/acpi", "/proc/interrupts", "/proc/kcore",
				"/proc/keys", "/proc/latency_stats", "/proc/timer_list", "/proc/timer_stats",
				"/proc/sched_debug", "/proc/scsi", "/proc/1/environ",
				"/sys/firmware", "/sys/devices/virtual/powercap", "/sys/devices/system/cpu",
			},
			// Поток attach уже ограничен воркером; вторая копия в логах Docker не нужна.
			LogConfig: container.LogConfig{Type: "none"},
			Runtime:   w.sb.runtime,
			// init (tini) собирает зомби и пробрасывает сигналы: программа не PID 1.
			Init:  &init,
			Tmpfs: tmpfs,
			Mounts: []mount.Mount{{
				Type: mount.TypeVolume, Source: w.volume, Target: "/work", ReadOnly: spec.Restartable,
			}},
			Resources: container.Resources{
				CgroupParent: os.Getenv("SANDBOX_CGROUP_PARENT"),
				Memory:       spec.MemoryBytes,
				MemorySwap:   spec.MemoryBytes, // swap запрещён: память = память+swap
				NanoCPUs:     int64(spec.CPUs * 1e9),
				PidsLimit:    &spec.PidsLimit,
				Ulimits: []*container.Ulimit{
					{Name: "nofile", Soft: 256, Hard: 256},
					{Name: "fsize", Soft: spec.FileSizeLimit, Hard: spec.FileSizeLimit},
					{Name: "core", Soft: 0, Hard: 0},
					{Name: "cpu", Soft: int64((spec.TimeLimit+time.Second-1)/time.Second) + 1, Hard: int64((spec.TimeLimit+time.Second-1)/time.Second) + 1},
				},
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("create container: %w", err)
	}
	return resp.ID, nil
}

// copyPending копирует добавленные файлы в WorkDir. Владелец — nobody, чтобы
// код мог создавать рядом файлы (например, компилятор — бинарник).
func (w *Workspace) copyPending(ctx context.Context, containerID string) error {
	w.mu.Lock()
	files := w.pending
	w.pending = map[string]file{}
	w.mu.Unlock()

	if len(files) == 0 && w.tests != "" {
		return nil
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdr := func(h *tar.Header) error {
		h.Uid, h.Gid, h.ModTime = 65534, 65534, time.Now()
		return tw.WriteHeader(h)
	}
	// Каталог box создаётся при первом копировании; повторная запись заголовка безвредна.
	if err := hdr(&tar.Header{Name: "box/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f := files[name]
		if err := hdr(&tar.Header{Name: "box/" + name, Mode: f.mode, Size: int64(len(f.data))}); err != nil {
			return err
		}
		if _, err := tw.Write(f.data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if _, err := w.sb.cli.CopyToContainer(ctx, containerID, client.CopyToContainerOptions{
		DestinationPath: "/work", Content: &buf, CopyUIDGID: true,
	}); err != nil {
		return fmt.Errorf("copy files to workspace: %w", err)
	}
	return nil
}

func (s *Sandbox) run(ctx context.Context, id string, spec RunSpec) (Result, error) {
	att, err := s.cli.ContainerAttach(ctx, id, client.ContainerAttachOptions{
		Stream: true, Stdin: true, Stdout: true, Stderr: true,
	})
	if err != nil {
		return Result{}, fmt.Errorf("attach: %w", err)
	}
	defer att.Close()

	// Ожидание подписывается до старта, чтобы не пропустить быстрое завершение.
	wait := s.cli.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNextExit})

	if _, err := s.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return Result{}, fmt.Errorf("start: %w", err)
	}
	started := time.Now()

	go func() {
		_, _ = att.Conn.Write(spec.Stdin)
		_ = att.CloseWrite()
	}()

	limit := newOutputLimit(spec.OutputLimit)
	out, errOut := &limitedBuffer{limit: limit}, &limitedBuffer{limit: limit}
	copied := make(chan error, 1)
	go func() {
		_, err := stdcopy.StdCopy(out, errOut, att.Reader)
		copied <- err
	}()

	statsCtx, stopStats := context.WithCancel(ctx)
	statsDone := make(chan Result, 1)
	go func() { statsDone <- s.sampleStats(statsCtx, id) }()
	defer stopStats()
	timer := time.NewTimer(spec.TimeLimit + containerStartupGrace)
	defer timer.Stop()
	var res Result
	kill := func() {
		killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = s.cli.ContainerKill(killCtx, id, client.ContainerKillOptions{})
	}
	var runErr error
	select {
	case <-wait.Result:
	case err := <-wait.Error:
		runErr = fmt.Errorf("wait: %w", err)
		kill()
	case <-timer.C:
		res.TimedOut = true
		kill()
	case <-limit.exceeded:
		res.OutputLimitExceeded = true
		kill()
	case <-ctx.Done():
		runErr = ctx.Err()
		kill()
	}
	res.WallTime = time.Since(started)
	// Attach закрывается принудительно при сбое Docker, чтобы не оставить горутину чтения.
	select {
	case <-copied:
	case <-time.After(5 * time.Second):
		att.Close()
		<-copied
	}
	stopStats()
	measured := <-statsDone
	res.PeakMemoryBytes, res.CPUTime = measured.PeakMemoryBytes, measured.CPUTime
	if runErr != nil {
		return Result{}, runErr
	}
	inspectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	info, err := s.cli.ContainerInspect(inspectCtx, id, client.ContainerInspectOptions{})
	if err != nil {
		return Result{}, fmt.Errorf("inspect: %w", err)
	}
	res.ExitCode = info.Container.State.ExitCode
	res.OOMKilled = info.Container.State.OOMKilled
	res.Stdout, res.Stderr = out.Bytes(), errOut.Bytes()
	select {
	case <-limit.exceeded:
		res.OutputLimitExceeded = true
	default:
	}
	return res, nil
}

// sampleStats даёт приблизительный пик: между опросами возможны всплески, cgroup
// удаляется с контейнером, а memory.peak Docker API не отдаёт. Сбой замера не
// превращает корректный запуск в системную ошибку.
func (s *Sandbox) sampleStats(ctx context.Context, id string) Result {
	var res Result
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		sampleCtx, cancel := context.WithTimeout(ctx, time.Second)
		stats, err := s.cli.ContainerStats(sampleCtx, id, client.ContainerStatsOptions{})
		if err == nil {
			var data container.StatsResponse
			if json.NewDecoder(stats.Body).Decode(&data) == nil {
				usage := data.MemoryStats.Usage
				inactive := data.MemoryStats.Stats["inactive_file"]
				if inactive == 0 {
					inactive = data.MemoryStats.Stats["total_inactive_file"]
				}
				usage -= min(usage, inactive)
				res.PeakMemoryBytes = max(res.PeakMemoryBytes, int64(min(usage, uint64(1<<63-1))))
				res.CPUTime = max(res.CPUTime, time.Duration(min(data.CPUStats.CPUUsage.TotalUsage, uint64(1<<63-1))))
			}
			_ = stats.Body.Close()
		}
		cancel()
		select {
		case <-ctx.Done():
			return res
		case <-ticker.C:
		}
	}
}

// outputLimit — общий для stdout и stderr лимит вывода. При превышении закрывает
// exceeded (один раз); данные сверх лимита отбрасываются, поток не блокируется.
type outputLimit struct {
	mu       sync.Mutex
	left     int64
	exceeded chan struct{}
	once     sync.Once
}

func newOutputLimit(n int64) *outputLimit {
	return &outputLimit{left: n, exceeded: make(chan struct{})}
}

// take резервирует место под n байт и возвращает, сколько из них можно сохранить.
func (l *outputLimit) take(n int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	keep := int(min(int64(n), max(l.left, 0)))
	l.left -= int64(n)
	if l.left < 0 {
		l.once.Do(func() { close(l.exceeded) })
	}
	return keep
}

// limitedBuffer — буфер одного потока вывода с общим лимитом.
type limitedBuffer struct {
	limit *outputLimit
	mu    sync.Mutex
	buf   bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if keep := b.limit.take(len(p)); keep > 0 {
		b.mu.Lock()
		b.buf.Write(p[:keep])
		b.mu.Unlock()
	}
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

var _ io.Writer = (*limitedBuffer)(nil)
