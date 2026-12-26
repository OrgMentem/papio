// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import "papio/internal/config"

func (s *Service) notifyConfig() config.Notify {
	if s.Live != nil {
		return s.Live.Config().Notify
	}
	return s.Config.Notify
}
