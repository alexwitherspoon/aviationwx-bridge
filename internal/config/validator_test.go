package config

import (
	"strings"
	"testing"
)

func validRTSPSBase() *Camera {
	return &Camera{
		ID:              "cam-1",
		Name:            "RTSP Cam",
		Type:            "rtsp",
		RTSP:            &RTSP{URL: "rtsps://192.168.1.1:7441/abc?enableSrtp"},
		IntervalSeconds: 60,
		RemotePath:      "cam-1",
	}
}

func TestValidateCameraCAFileRequiresTLSVerify(t *testing.T) {
	t.Run("ca_file without tls_verify is rejected", func(t *testing.T) {
		cam := validRTSPSBase()
		cam.RTSP.CAFile = "/data/certs/cam-ca.pem"
		err := validateCamera(cam, 0)
		if err == nil || !strings.Contains(err.Error(), "ca_file requires") {
			t.Fatalf("want ca_file requires tls_verify error, got %v", err)
		}
	})

	t.Run("ca_file with tls_verify is accepted", func(t *testing.T) {
		cam := validRTSPSBase()
		cam.RTSP.TLSVerify = true
		cam.RTSP.CAFile = "/data/certs/cam-ca.pem"
		if err := validateCamera(cam, 0); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("tls_verify alone is accepted", func(t *testing.T) {
		cam := validRTSPSBase()
		cam.RTSP.TLSVerify = true
		if err := validateCamera(cam, 0); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}
