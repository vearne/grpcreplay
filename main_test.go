package main

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/vearne/grpcreplay/config"
	"github.com/vearne/grpcreplay/http2"
)

func validSettings() *config.AppSettings {
	return &config.AppSettings{
		InputFileDir:           []string{"/tmp"},
		InputFileReadDepth:     100,
		InputFileReplaySpeed:   1,
		OutputGRPC:             []string{"127.0.0.1:80"},
		OutputGRPCWorkerNumber: 5,
		OutputGRPCTimeout:      time.Second,
		Codec:                  "simple",
	}
}

func TestValidateSettings(t *testing.T) {
	assert.Nil(t, validateSettings(validSettings()))

	cases := map[string]func(s *config.AppSettings){
		"no input":      func(s *config.AppSettings) { s.InputFileDir = nil },
		"no output":     func(s *config.AppSettings) { s.OutputGRPC = nil },
		"invalid addr":  func(s *config.AppSettings) { s.InputRAW = []string{"127.0.0.1"} },
		"unknown codec": func(s *config.AppSettings) { s.Codec = "xml" },
		"zero speed":    func(s *config.AppSettings) { s.InputFileReplaySpeed = 0 },
		"NaN speed":     func(s *config.AppSettings) { s.InputFileReplaySpeed = math.NaN() },
		"zero depth":    func(s *config.AppSettings) { s.InputFileReadDepth = 0 },
		"no worker":     func(s *config.AppSettings) { s.OutputGRPCWorkerNumber = 0 },
		"zero timeout":  func(s *config.AppSettings) { s.OutputGRPCTimeout = 0 },
	}
	for name, change := range cases {
		s := validSettings()
		change(s)
		assert.NotNil(t, validateSettings(s), name)
	}
}

func TestWaitTimeoutWithoutProto(t *testing.T) {
	old := http2.WaitDefaultDuration
	defer func() { http2.WaitDefaultDuration = old }()

	parseSettings(&config.AppSettings{WaitDefaultDuration: 3 * time.Second})
	assert.Equal(t, 3*time.Second, http2.WaitDefaultDuration)
}
