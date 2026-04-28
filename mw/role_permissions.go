package mw

import (
	"strings"
	"sync"

	"vindr-lab-api/utils"
)

var mapRoleRank = map[string]int{
	"PO":         0,
	"PO_PARTNER": 1,
	"REVIEWER":   2,
	"ANNOTATOR":  4,
	"GUEST":      8,
}

var mapScope = map[string]string{
	"C": "create",
	"R": "read",
	"U": "update",
	"D": "delete",
}

type rolePermissions map[string]map[string]map[string]bool

var (
	rolePermsOnce sync.Once
	rolePerms     rolePermissions
	rolePermsErr  error
)

func loadRolePermissions() {
	rolePerms = make(rolePermissions)
	var header []string

	rolePermsErr = utils.ReadCSVByLines("conf/permissions.csv", func(items []string) {
		if len(items) == 0 {
			return
		}
		if items[0] == "X" {
			header = items
			return
		}
		if len(header) == 0 {
			return
		}

		resource := strings.TrimSpace(items[0])
		if resource == "" {
			return
		}

		for i := 1; i < len(items) && i < len(header); i++ {
			cell := strings.TrimSpace(items[i])
			if cell == "" {
				continue
			}
			role := strings.TrimSpace(header[i])
			if role == "" {
				continue
			}

			for _, r := range []rune(cell) {
				scope := mapScope[string(r)]
				if scope == "" {
					continue
				}
				if _, ok := rolePerms[role]; !ok {
					rolePerms[role] = make(map[string]map[string]bool)
				}
				if _, ok := rolePerms[role][resource]; !ok {
					rolePerms[role][resource] = make(map[string]bool)
				}
				rolePerms[role][resource][scope] = true
			}
		}
	})
}

func getPrimaryRole(roles []string) string {
	primary := ""
	rank := 10000
	for _, role := range roles {
		if r, ok := mapRoleRank[role]; ok {
			if r < rank {
				rank = r
				primary = role
			}
		}
	}
	return primary
}

func hasRolePermission(roles []string, resource, scope string) bool {
	primaryRole := getPrimaryRole(roles)
	if primaryRole == "" {
		return false
	}

	rolePermsOnce.Do(loadRolePermissions)
	if rolePermsErr != nil {
		return false
	}

	if byResource, ok := rolePerms[primaryRole]; ok {
		if byScope, ok := byResource[resource]; ok {
			return byScope[scope]
		}
	}

	return false
}
