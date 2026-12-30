package server

import (
	"context"
	"errors"
	"testing"

	"github.com/proshik/krill/internal/api"
)

func TestNotificationStockWriteLockFallback(t *testing.T) {
	s := &Server{}
	unlock, err := s.lockStockWrite(t.Context())
	if err != nil || unlock == nil {
		t.Fatal("ordinary stock server has no release")
	}
	unlock()
	var denied *api.Error
	fallbackCalled := false
	s.apiSvc = api.NewService(nil, nil, nil)
	s.apiSvc.SetDomainWriteLock(func(context.Context) (func(), error) {
		fallbackCalled = true
		return nil, errors.New("API fence refused the write")
	})
	if unlock, err = s.lockStockWrite(t.Context()); unlock != nil || !errors.As(err, &denied) || denied.Code != api.CodeIngressLocked || !fallbackCalled {
		t.Fatal("API fence was not used as fallback")
	}
	called := 0
	s.SetStockWriteLock(func(ctx context.Context) (func(), error) { return func() { called++ }, nil })
	unlock, err = s.lockStockWrite(t.Context())
	if err != nil || unlock == nil {
		t.Fatal("explicit fence did not override fallback")
	}
	unlock()
	if called != 1 {
		t.Fatal("explicit fence did not release")
	}
	s.apiSvc = nil
	s.SetStockWriteLock(nil)
	s.panel.ingress = &clientIngressProvider{}
	if unlock, err = s.lockStockWrite(t.Context()); unlock != nil || !errors.As(err, &denied) || denied.Code != api.CodeIngressLocked {
		t.Fatal("installed panel without the API did not fail closed")
	}
}
