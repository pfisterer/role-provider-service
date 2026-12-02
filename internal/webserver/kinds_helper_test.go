package webserver

import "github.com/pfisterer/role-provider-service/internal/common"

// defaultKinds is the vocabulary of group kinds the service uses when GROUP_KINDS is not set.
var defaultKinds, _ = common.NewKinds(common.DefaultGroupKinds)
