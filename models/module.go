package models

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kbinani/screenshot"
	"github.com/viam-labs/screenshot-cam/subproc"
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/data"
	"go.viam.com/rdk/gostream"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/pointcloud"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/utils"
	"golang.org/x/sys/windows"
)

var (
	Screenshot                      = resource.NewModel("viam", "screenshot-cam", "screenshot")
	errUnimplemented                = errors.New("unimplemented")
	_                 camera.Camera = (*screenshotCamScreenshot)(nil)
	shouldSpawnCached               = subproc.ShouldSpawn()
)

func init() {
	resource.RegisterComponent(camera.API, Screenshot,
		resource.Registration[camera.Camera, *Config]{
			Constructor: newScreenshotCamScreenshot,
		},
	)
}

type Config struct {
	resource.TriviallyValidateConfig
	// index of display to capture (relevant when there are multiple monitors)
	DisplayIndex int `json:"display_index"`
	// when true, use a persistent child process that continuously captures
	// screenshots into a ring buffer. When false (default), spawn a one-shot
	// child process per capture request.
	PersistentMode bool `json:"persistent_mode,omitempty"`
	// number of slots in the frame ring buffer (minimum 4, rounded up to a
	// power of 2; only used in persistent mode).
	BufferSize int `json:"buffer_size,omitempty"`
	// target resize dimensions for captured screenshots (0 = use default behavior)
	ResizeWidth  int `json:"resize_width,omitempty"`
	ResizeHeight int `json:"resize_height,omitempty"`
	// most screenshots per second to capture (persistent mode only; 0 = default of 10).
	MaxFPS float64 `json:"max_fps,omitempty"`
}

type screenshotCamScreenshot struct {
	resource.AlwaysRebuild
	name resource.Name

	logger       logging.Logger
	cfg          *Config
	hasWarnedTmp atomic.Bool

	cancelCtx  context.Context
	cancelFunc func()

	// persistent child subprocess used in session 0 mode. nil until first use,
	// re-created after any I/O failure. closed is set by Close so that a
	// concurrent or later Images call cannot start a child nobody will close.
	// Both are guarded by childMu.
	childMu sync.Mutex
	child   *subproc.PersistentChild
	closed  bool
}

func newScreenshotCamScreenshot(ctx context.Context, deps resource.Dependencies, rawConf resource.Config, logger logging.Logger) (camera.Camera, error) {
	conf, err := resource.NativeConfig[*Config](rawConf)
	if err != nil {
		return nil, err
	}
	if conf.MaxFPS < 0 {
		return nil, fmt.Errorf("max_fps must not be negative, got %g", conf.MaxFPS)
	}

	cancelCtx, cancelFunc := context.WithCancel(context.Background())
	if !subproc.ShouldSpawn() {
		// note: this will be wrong in the ShouldSpawn case so we don't log it
		logger.Infof("Displays for screenshotting: %d", screenshot.NumActiveDisplays())
	}

	s := &screenshotCamScreenshot{
		name:       rawConf.ResourceName(),
		logger:     logger,
		cfg:        conf,
		cancelCtx:  cancelCtx,
		cancelFunc: cancelFunc,
	}
	if subproc.ShouldSpawn() && conf.PersistentMode {
		// Start capturing early so frames are ready, but don't fail the build:
		// at the Windows login screen there is no user session to capture yet.
		// Images retries and returns the error until a user logs in.
		s.childMu.Lock()
		_, err := s.getOrStartPersistentChild()
		s.childMu.Unlock()
		if err != nil {
			logger.Warnf("screen capture not started yet: %s", err)
		}
	}
	return s, nil
}

func (s *screenshotCamScreenshot) Name() resource.Name {
	return s.name
}

func (s *screenshotCamScreenshot) Stream(ctx context.Context, errHandlers ...gostream.ErrorHandler) (gostream.VideoStream, error) {
	return nil, errUnimplemented
}

// CheckSession warns if you're not in the active console session.
func CheckSession(logger logging.Logger) error {
	var sid uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &sid); err != nil {
		return err
	}
	active := windows.WTSGetActiveConsoleSessionId()
	logger.Debugf("current session %d, active session %d", sid, active)
	if sid != active {
		logger.Warnw("current session is not the active session", "current", sid, "active", active)
	}
	return nil
}

// getOrStartPersistentChild returns the cached persistent child, starting one if needed.
// The caller must hold s.childMu.
func (s *screenshotCamScreenshot) getOrStartPersistentChild() (*subproc.PersistentChild, error) {
	if s.closed {
		return nil, errors.New("camera is closed")
	}
	if s.child != nil {
		return s.child, nil
	}
	bufSize := s.cfg.BufferSize
	if bufSize < 4 {
		bufSize = 4
	}
	cmdArgs := "-mode persistent"
	if s.cfg.MaxFPS > 0 {
		cmdArgs += fmt.Sprintf(" -max-fps %g", s.cfg.MaxFPS)
	}
	if s.cfg.ResizeWidth > 0 && s.cfg.ResizeHeight > 0 {
		cmdArgs += fmt.Sprintf(" -resize-width %d -resize-height %d", s.cfg.ResizeWidth, s.cfg.ResizeHeight)
	}
	child, err := subproc.StartPersistentChild(cmdArgs, uint32(s.cfg.DisplayIndex), bufSize)
	if err != nil {
		return nil, err
	}
	// Drain child stderr in the background. zap log lines from the subprocess
	// land here; surface them through our logger so they show up in module logs.
	go func(r *bufio.Reader) {
		for {
			line, err := r.ReadString('\n')
			if len(line) > 0 {
				s.logger.Debugf("[child] %s", line)
			}
			if err != nil {
				return
			}
		}
	}(bufio.NewReader(child.Stderr()))
	// Supervisor: if the child dies unexpectedly, exit the module process so
	// the viam-server/agent can restart us cleanly. Only fires on crashes —
	// clean shutdowns via Close() set Closed() and are ignored.
	go func(c *subproc.PersistentChild) {
		<-c.Done()
		if c.Closed() {
			return
		}
		s.logger.Errorf("screenshot-cam persistent child died unexpectedly; exiting module process")
		os.Exit(1)
	}(child)
	s.child = child
	return child, nil
}

func (s *screenshotCamScreenshot) captureImageBytes(ctx context.Context) ([]byte, error) {
	if !shouldSpawnCached {
		// note: this code isn't reachable on windows in service mode; the NON ShouldSpawn
		// path hits the persistent child below.
		if err := CheckSession(s.logger); err != nil {
			s.logger.Errorf("error in CheckSession: %s", err)
		}
		img, err := screenshot.CaptureDisplay(s.cfg.DisplayIndex)
		if err != nil {
			if err := windows.GetLastError(); err != nil {
				s.logger.Warnf("windows last error %s", err)
			}
			return nil, err
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(bufio.NewWriter(&buf), img, nil); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	} else if s.cfg.PersistentMode {
		s.childMu.Lock()
		child, err := s.getOrStartPersistentChild()
		s.childMu.Unlock()
		if err != nil {
			return nil, err
		}
		jpegBytes, err := child.LatestFrame(ctx)
		if err != nil {
			return nil, err
		}
		return jpegBytes, nil
	}
	td := os.TempDir()
	if strings.ToLower(td) == "c:\\windows\\systemtemp" {
		// this is an experimental workaround for an access denied bug we've seen
		newTd := "C:\\windows\\TEMP"
		if s.hasWarnedTmp.CompareAndSwap(false, true) {
			s.logger.Warnf("applying workaround to rewrite tempdir from %s to %s", td, newTd)
		}
		td = newTd
	}
	capturePath := filepath.Join(td, fmt.Sprintf("screenshot-cam-%d.jpg", rand.IntN(1000000)))
	// careful: if you modify the SpawnSelf call, think through the recursion risk. The spawned subprocess
	// should not itself check ShouldSpawn and spawn again. (Because if ShouldSpawn breaks, you'll create
	// infinite subprocs).
	if err := subproc.SpawnSelf(fmt.Sprintf(" -mode child -path %s -display %d", capturePath, s.cfg.DisplayIndex)); err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(capturePath) }()
	buf, err := os.ReadFile(capturePath)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

func (s *screenshotCamScreenshot) Images(ctx context.Context, filterSourceNames []string, extra map[string]interface{}) ([]camera.NamedImage, resource.ResponseMetadata, error) {
	raw, err := s.captureImageBytes(ctx)
	if err != nil {
		return nil, resource.ResponseMetadata{}, err
	}

	named, err := camera.NamedImageFromBytes(raw, "screen", utils.MimeTypeJPEG, data.Annotations{})
	if err != nil {
		return nil, resource.ResponseMetadata{}, err
	}
	return []camera.NamedImage{
		named,
	}, resource.ResponseMetadata{CapturedAt: time.Now()}, nil
}

func (s *screenshotCamScreenshot) NextPointCloud(ctx context.Context, extra map[string]any) (pointcloud.PointCloud, error) {
	return nil, errUnimplemented
}

func (s *screenshotCamScreenshot) Properties(ctx context.Context) (camera.Properties, error) {
	return camera.Properties{
		MimeTypes: []string{"image/jpeg"},
	}, nil
}

func (s *screenshotCamScreenshot) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	return nil, errUnimplemented
}

func (s *screenshotCamScreenshot) Status(ctx context.Context) (map[string]interface{}, error) {
	return map[string]interface{}{}, nil
}

func (s *screenshotCamScreenshot) Close(context.Context) error {
	s.cancelFunc()
	s.childMu.Lock()
	s.closed = true
	c := s.child
	s.child = nil
	s.childMu.Unlock()
	if c != nil {
		if err := c.Close(); err != nil {
			s.logger.Warnf("error closing persistent child: %s", err)
		}
	}
	return nil
}

func (s *screenshotCamScreenshot) Geometries(context.Context, map[string]interface{}) ([]spatialmath.Geometry, error) {
	return nil, errUnimplemented
}
