package settings

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/store"
)

// Backend is the stored-settings store the Service needs.
type Backend interface {
	Get(area string) (*store.SettingsRecord, error)
	Put(area string, values map[string]string, adminID string) error
	Lock()
	Unlock()
}

// Service is the read and save API of the web-editable settings. The admin
// pages call it; it owns validation, the file-wins rule, credential handling
// and the audit log.
type Service struct {
	backend Backend
	// base returns the running configuration and the keys its file set.
	base   func() (*config.Config, config.FileKeys)
	logger *slog.Logger
	// check, when set, may refuse a merged area (for example a ClamAV switch
	// whose pipeline stage the file disabled). It returns nil to accept.
	check func(area string, merged map[string]string) *FieldError
	// saved, when set, is called after a successful write so the node applies
	// the change at once instead of waiting for the replicated apply.
	saved func()
}

// NewService builds a Service. base must not return nil.
func NewService(b Backend, base func() (*config.Config, config.FileKeys), logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{backend: b, base: base, logger: logger}
}

// SetCheck installs the area constraint hook.
func (s *Service) SetCheck(f func(area string, merged map[string]string) *FieldError) { s.check = f }

// SetSaved installs the post-save hook.
func (s *Service) SetSaved(f func()) { s.saved = f }

// Resolve returns the current effective settings of every area.
func (s *Service) Resolve() *Resolved {
	cfg, fk := s.base()
	return Resolve(cfg, fk, s.backend.Get, s.logger)
}

// Effective returns the effective fields of one area, in display order.
// Credentials never carry a value; SecretSet says whether one is in effect.
func (s *Service) Effective(area string) ([]Field, error) {
	if _, ok := specs[area]; !ok {
		return nil, fmt.Errorf("%w: %q", store.ErrSettingsArea, area)
	}
	return s.Resolve().fields(area), nil
}

// Save validates and stores changes to one area on behalf of adminID.
//
// values holds the keys being set. A key the file set is refused with
// set_in_file. An empty credential keeps the stored one; any other empty
// value is refused as required. clear lists keys to remove from the stored
// record (the key then falls back to the file or default value); for a
// credential it is the explicit way to unset it.
//
// The write is one plain PUT of the whole area, made under a per-node mutex
// around the read-modify-write. Two admins saving the same area on different
// nodes at once are last writer wins; nothing here claims otherwise.
//
// A validation failure is a *FieldError naming the field; nothing is written.
func (s *Service) Save(area, adminID string, values map[string]string, clear []string) error {
	if _, ok := specs[area]; !ok {
		return fmt.Errorf("%w: %q", store.ErrSettingsArea, area)
	}
	cfg, fk := s.base()

	s.backend.Lock()
	err := s.saveLocked(area, adminID, cfg, fk, values, clear)
	s.backend.Unlock()
	if err != nil {
		return err
	}
	if s.saved != nil {
		s.saved()
	}
	return nil
}

func (s *Service) saveLocked(area, adminID string, cfg *config.Config, fk config.FileKeys, values map[string]string, clear []string) error {
	rec, err := s.backend.Get(area)
	if err != nil {
		// An unreadable record is replaced rather than blocking every edit.
		s.logger.Warn("settings: invalid stored value", "area", area, "reason", "record unreadable")
		rec = nil
	}
	old := map[string]string{}
	if rec != nil {
		for k, v := range rec.Values {
			old[k] = v
		}
	}
	oldVals, _, _ := mergeArea(area, cfg, fk, old, s.logger, false)

	next := make(map[string]string, len(old)+len(values))
	for k, v := range old {
		next[k] = v
	}

	touched := make([]string, 0, len(values)+len(clear))
	for _, k := range clear {
		sp, ok := specFor(area, k)
		if !ok {
			return &FieldError{Area: area, Field: k, Code: CodeUnknownField}
		}
		if fk.Has(sp.fileKey) {
			return &FieldError{Area: area, Field: k, Code: CodeSetInFile}
		}
		delete(next, k)
		touched = append(touched, k)
	}
	// Deterministic order, so the first error reported is stable.
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		sp, ok := specFor(area, k)
		if !ok {
			return &FieldError{Area: area, Field: k, Code: CodeUnknownField}
		}
		v := values[k]
		if sp.secret && v == "" {
			continue // keeps the stored credential
		}
		if fk.Has(sp.fileKey) {
			return &FieldError{Area: area, Field: k, Code: CodeSetInFile}
		}
		if sp.kind != kindZones && strings.TrimSpace(v) == "" {
			return &FieldError{Area: area, Field: k, Code: CodeRequired}
		}
		norm, code := sp.validate(v)
		if code != "" {
			return &FieldError{Area: area, Field: k, Code: code}
		}
		next[k] = norm
		touched = append(touched, k)
	}

	newVals, _, _ := mergeArea(area, cfg, fk, next, nopLogger, true)
	if key, code := crossCheck(area, newVals); code != "" {
		return &FieldError{Area: area, Field: key, Code: code}
	}
	if fe := credentialCheck(area, fk, values, oldVals, newVals); fe != nil {
		return fe
	}
	if s.check != nil {
		if fe := s.check(area, newVals); fe != nil {
			if fe.Area == "" {
				fe.Area = area
			}
			return fe
		}
	}

	if err := s.backend.Put(area, next, adminID); err != nil {
		return fmt.Errorf("saving %s settings: %w", area, err)
	}
	s.audit(area, adminID, touched, oldVals, newVals)
	return nil
}

// credentialCheck refuses a save that would send the rspamd password in
// effect to a different scanner address. Changing the effective url needs a
// new password (or the password cleared) in the same save; a password set in
// the configuration file pins the url entirely, so the web admin can never
// redirect an operator-set credential.
func credentialCheck(area string, fk config.FileKeys, values, oldVals, newVals map[string]string) *FieldError {
	if area != store.SettingsAreaRspamd || oldVals["url"] == newVals["url"] || oldVals["password"] == "" {
		return nil
	}
	if fk.Has("antispam.rspamd.password") {
		return &FieldError{Area: area, Field: "url", Code: CodeURLPinnedByFile}
	}
	if values["password"] != "" || newVals["password"] == "" {
		return nil // a new password, or the old one cleared
	}
	return &FieldError{Area: area, Field: "password", Code: CodeReentryRequired}
}

var nopLogger = slog.New(slog.NewTextHandler(discard{}, nil))

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// audit logs each touched key whose effective value changed. A credential is
// logged as changed or cleared, never with a value.
func (s *Service) audit(area, adminID string, touched []string, oldVals, newVals map[string]string) {
	slices.Sort(touched)
	touched = slices.Compact(touched)
	for _, k := range touched {
		sp, _ := specFor(area, k)
		o, n := oldVals[k], newVals[k]
		if o == n {
			continue
		}
		if sp.secret {
			state := "changed"
			if n == "" {
				state = "cleared"
			}
			s.logger.Info("settings: changed", "admin", adminID, "area", area, "key", k, "change", state)
			continue
		}
		s.logger.Info("settings: changed", "admin", adminID, "area", area, "key", k, "old", o, "new", n)
	}
}

// IsFieldError unwraps err to a *FieldError.
func IsFieldError(err error) (*FieldError, bool) {
	var fe *FieldError
	if errors.As(err, &fe) {
		return fe, true
	}
	return nil, false
}
