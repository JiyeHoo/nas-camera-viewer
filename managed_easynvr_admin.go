package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"time"
)

const easyNVRAdminUser = "admin"

type managedEasyNVRAdmin struct {
	client   *easyNVRClient
	password string
	login    easyNVRLogin
	renewAt  time.Time
}

func (s *managedEasyNVR) setupAdmin(ctx context.Context, port int) error {
	client, err := newEasyNVRClient(easyNVROrigin(port))
	if err != nil {
		return err
	}
	password, err := s.adminPassword()
	if err != nil {
		return err
	}
	login, err := client.Login(ctx, easyNVRAdminUser, password)
	if err != nil {
		// A prior launch may have persisted the new password before its reset
		// request reached the local vendor service.
		initial, err := client.Login(ctx, easyNVRAdminUser, easyNVRAdminUser)
		if err != nil || !initial.RequiresReset {
			return errors.New("接入服务的初始管理授权失败，请重试。")
		}
		if err := client.ResetAccount(ctx, initial, easyNVRAdminUser, password); err != nil {
			return errors.New("无法初始化接入服务的管理授权，请重试。")
		}
		login, err = client.Login(ctx, easyNVRAdminUser, password)
		if err != nil {
			return errors.New("无法验证接入服务的管理授权，请重试。")
		}
	}
	if login.RequiresReset || login.Token == "" {
		return errors.New("接入服务的管理授权尚未完成。")
	}
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	s.admin = managedEasyNVRAdmin{client: client, password: password, login: login, renewAt: easyNVRAdminRenewal(login)}
	return nil
}

func (s *managedEasyNVR) adminPassword() (string, error) {
	path := filepath.Join(s.root, "admin.json")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		var material [32]byte
		if _, err := rand.Read(material[:]); err != nil {
			return "", err
		}
		if err := writePrivateDocument(path, base64.RawURLEncoding.EncodeToString(material[:]), true); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	raw, err := readPrivateDocument(path)
	if err != nil {
		return "", err
	}
	var password string
	if err := decodeDocument(raw, &password); err != nil {
		return "", errors.New("接入服务的私有管理配置无法读取。")
	}
	material, err := base64.RawURLEncoding.DecodeString(password)
	if err != nil || len(material) != 32 {
		return "", errors.New("接入服务的私有管理配置无效。")
	}
	return password, nil
}

func (s *managedEasyNVR) adminSession(ctx context.Context) (*easyNVRClient, string, error) {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	admin := &s.admin
	if admin.client == nil {
		return nil, "", errors.New("接入服务尚未就绪。")
	}
	if time.Now().After(admin.renewAt) {
		login, err := admin.client.Login(ctx, easyNVRAdminUser, admin.password)
		if err != nil || login.RequiresReset || login.Token == "" {
			return nil, "", errors.New("接入服务管理授权已失效，请重试。")
		}
		admin.login = login
		admin.renewAt = easyNVRAdminRenewal(login)
	}
	return admin.client, admin.login.Token, nil
}

func easyNVRAdminRenewal(login easyNVRLogin) time.Time {
	interval := 10 * time.Minute
	if login.Timeout > 0 {
		interval = min(interval, login.Timeout/2)
	}
	return time.Now().Add(interval)
}
