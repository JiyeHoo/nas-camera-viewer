package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestGo2RTCStreamErrorsAreActionableAndPrivate(t *testing.T) {
	const secret = "xiaomi://account:cn@192.168.1.23?token=sensitive"
	for _, trial := range []struct {
		status          int
		body            string
		err, contextErr error
		want            go2rtcImportIssue
	}{
		{http.StatusInternalServerError, "streams: " + secret + ": Get https://example.com/token: lookup example.com: no such host", nil, nil, xiaomiCloudFailure},
		{http.StatusInternalServerError, "streams: " + secret + ": miss: auth: example payload", nil, nil, xiaomiAuthFailure},
		{http.StatusInternalServerError, "streams: " + secret + ": cs2: read udp: i/o timeout", nil, nil, xiaomiNetworkFailure},
		{http.StatusInternalServerError, "streams: " + secret + ": xiaomi: probe: no audio", nil, nil, xiaomiProfileFailure},
		{http.StatusOK, `{"private": "` + secret + `"}`, nil, nil, xiaomiMediaFailure},
		{http.StatusNotFound, "", nil, nil, xiaomiRegisterFailure},
		{0, "", errors.New(secret), nil, xiaomiServiceFailure},
		{0, "", errors.New(secret), context.DeadlineExceeded, xiaomiDeadline},
	} {
		result := classifyGo2RTCStream(trial.status, []byte(trial.body), trial.err, trial.contextErr)
		if result != trial.want || strings.Contains(result.Message, secret) ||
			strings.Contains(result.Message, "192.168.") || strings.Contains(result.Message, "token=") {
			t.Fatalf("unexpected diagnostic: %+v", result)
		}
	}
}
