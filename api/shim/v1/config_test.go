package v1

import (
	"context"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewConfig(t *testing.T) {
	tests := map[string]struct {
		annotations map[string]string
		assertCfg   func(t *testing.T, cfg *Config)
	}{
		"ports": {
			annotations: map[string]string{
				CRIContainerNameAnnotation: "container1",
				PortsAnnotationKey:         "container0=1234;container1=80,81;container2=8080",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, []uint16{80, 81}, cfg.Ports)
			},
		},
		"stop signal and timeout": {
			annotations: map[string]string{
				CRIContainerNameAnnotation: "container1",
				StopSignalAnnotationKey:    "SIGINT",
				StopTimeoutAnnotationKey:   "45s",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, syscall.SIGINT, cfg.StopSignal)
				assert.Equal(t, 45*time.Second, cfg.StopTimeout)
			},
		},
		"cpu activity threshold": {
			annotations: map[string]string{
				CRIContainerNameAnnotation: "container1",
				CPUActivityAnnotationKey:   "2.5",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.InDelta(t, 2.5, cfg.CPUActivityThreshold, 0.0001)
			},
		},
		"stop defaults": {
			annotations: map[string]string{CRIContainerNameAnnotation: "container1"},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Nil(t, cfg.StopSignal)
				assert.Equal(t, 30*time.Second, cfg.StopTimeout)
			},
		},
		"container names": {
			annotations: map[string]string{
				CRIContainerNameAnnotation:  "container1",
				ContainerNamesAnnotationKey: "container0,container1,container2",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, "container1", cfg.ContainerName)
				assert.Equal(t, []string{"container0", "container1", "container2"},
					cfg.ZeropodContainerNames)
			},
		},
		"scaledown duration": {
			annotations: map[string]string{
				ScaleDownDurationAnnotationKey: "5m",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, time.Minute*5, cfg.ScaleDownDuration)
			},
		},
		"disable checkpointing": {
			annotations: map[string]string{
				DisableCheckpoiningAnnotationKey: "true",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.True(t, cfg.DisableCheckpointing)
			},
		},
		"enable checkpointing": {
			annotations: map[string]string{
				DisableCheckpoiningAnnotationKey: "false",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.False(t, cfg.DisableCheckpointing)
			},
		},
		"dry run": {
			annotations: map[string]string{
				DryRunAnnotationKey: "true",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.True(t, cfg.DryRun)
			},
		},
		"dry run default false": {
			annotations: map[string]string{},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.False(t, cfg.DryRun)
			},
		},
		"predump": {
			annotations: map[string]string{
				PreDumpAnnotationKey: "true",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.True(t, cfg.PreDump)
			},
		},
		"disable predump": {
			annotations: map[string]string{
				PreDumpAnnotationKey: "false",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.False(t, cfg.PreDump)
			},
		},
		"proxy timeout": {
			annotations: map[string]string{
				ProxyTimeoutAnnotationKey: "30s",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, time.Second*30, cfg.ProxyTimeout)
			},
		},
		"proxy timeout zero disables the limit": {
			annotations: map[string]string{
				ProxyTimeoutAnnotationKey: "0s",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, time.Duration(0), cfg.ProxyTimeout)
			},
		},
		"restore cpu boost on by default": {
			annotations: map[string]string{},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, defaultRestoreCPUBoost, cfg.RestoreCPUBoost)
				assert.False(t, cfg.AllowIOUring)
			},
		},
		"restore cpu boost true uses the default window": {
			annotations: map[string]string{RestoreCPUBoostAnnotationKey: "true"},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, defaultRestoreCPUBoost, cfg.RestoreCPUBoost)
			},
		},
		"restore cpu boost duration": {
			annotations: map[string]string{RestoreCPUBoostAnnotationKey: "2500ms"},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, 2500*time.Millisecond, cfg.RestoreCPUBoost)
			},
		},
		"restore cpu boost false": {
			annotations: map[string]string{RestoreCPUBoostAnnotationKey: "false"},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, time.Duration(0), cfg.RestoreCPUBoost)
			},
		},
		"proxy timeout default": {
			annotations: map[string]string{},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, defaultProxyTimeout, cfg.ProxyTimeout)
			},
		},
		"connect timeout": {
			annotations: map[string]string{
				ConnectTimeoutAnnotationKey: "30s",
			},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, time.Second*30, cfg.ConnectTimeout)
			},
		},
		"connect timeout default": {
			annotations: map[string]string{},
			assertCfg: func(t *testing.T, cfg *Config) {
				assert.Equal(t, defaultConnectTimeout, cfg.ConnectTimeout)
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if tc.annotations[PreDumpAnnotationKey] == "true" && runtime.GOARCH == "arm64" {
				t.Skip("skipping pre-dump test as it's not supported on arm64")
			}
			cfg, err := NewConfig(context.Background(), &specs.Spec{
				Annotations: tc.annotations,
			})
			require.NoError(t, err)
			tc.assertCfg(t, cfg)
		})
	}
}

func TestNewConfigDryRunMigrateConflict(t *testing.T) {
	cfg, err := NewConfig(context.Background(), &specs.Spec{
		Annotations: map[string]string{
			CRIContainerNameAnnotation: "app",
			DryRunAnnotationKey:        "true",
			MigrateAnnotationKey:       "app",
			LiveMigrateAnnotationKey:   "app",
		},
	})
	require.NoError(t, err)
	assert.True(t, cfg.DryRun)
	assert.False(t, cfg.AnyMigrationEnabled())
}

func TestParseSignal(t *testing.T) {
	for in, want := range map[string]syscall.Signal{
		"SIGTERM": syscall.SIGTERM, "term": syscall.SIGTERM, " SIGINT ": syscall.SIGINT,
	} {
		got, err := ParseSignal(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"SIGKILL", "9", "nope", ""} {
		_, err := ParseSignal(in)
		assert.Error(t, err, in)
	}
}

func TestNewConfigNegativeProxyTimeout(t *testing.T) {
	_, err := NewConfig(context.Background(), &specs.Spec{
		Annotations: map[string]string{
			PortsAnnotationKey:        "app=8080",
			ProxyTimeoutAnnotationKey: "-1s",
		},
	})
	require.Error(t, err)
}

func TestNewConfigInvalidRestoreCPUBoost(t *testing.T) {
	for _, v := range []string{"fast", "-1s"} {
		_, err := NewConfig(context.Background(), &specs.Spec{
			Annotations: map[string]string{PortsAnnotationKey: "app=8080", RestoreCPUBoostAnnotationKey: v},
		})
		require.Error(t, err, v)
	}
}
