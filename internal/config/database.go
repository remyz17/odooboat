package config

import (
	"regexp"
	"strings"
)

// databaseNameRe is Odoo's rule for database names (odoo/service/db.py,
// DBNAME_PATTERN), applied to every name odooboat creates or is given.
var databaseNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)

// DatabaseNameRule is the rule as error messages state it.
const DatabaseNameRule = `^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`

// ReservedDatabasePrefixes mark throwaway and in-progress datasets (ADR 0012
// §1). A configured or user-chosen name never starts with one.
var ReservedDatabasePrefixes = []string{"ob-test-", "ob-restore-"}

// ValidDatabaseName applies Odoo's name rule only; reserved prefixes pass.
func ValidDatabaseName(name string) bool { return databaseNameRe.MatchString(name) }

// ReservedDatabasePrefix returns the reserved prefix name starts with, or "".
func ReservedDatabasePrefix(name string) string {
	for _, prefix := range ReservedDatabasePrefixes {
		if strings.HasPrefix(name, prefix) {
			return prefix
		}
	}
	return ""
}

// validateDatabase checks an authored database section.
func validateDatabase(c *collector, ref docRef, authored string, settings *DatabaseSettings) {
	if settings == nil || settings.Name == nil {
		return
	}
	name := *settings.Name
	switch {
	case !ValidDatabaseName(name):
		c.addField(ErrAuthored, FieldDatabaseName, ref.ref(authored+".name"),
			"database name must match Odoo's rule "+DatabaseNameRule, name, "")
	case ReservedDatabasePrefix(name) != "":
		c.addField(ErrAuthored, FieldDatabaseName, ref.ref(authored+".name"),
			"database name must not start with the reserved prefix \""+ReservedDatabasePrefix(name)+"\"", name,
			"ob-test- and ob-restore- name throwaway and in-progress datasets")
	}
}
