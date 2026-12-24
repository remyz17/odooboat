package config

import (
	"regexp"
	"strconv"
	"strings"
)

// databaseNameRe is Odoo's rule for database names (odoo/service/db.py,
// DBNAME_PATTERN), applied to every name odooboat creates or is given.
var databaseNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)

// DatabaseNameRule is the rule as error messages state it.
const DatabaseNameRule = `^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`

// ReservedDatabasePrefixes mark throwaway and in-progress datasets (ADR 0012
// §1), and the templates of new ones (ADR 0015 §4). A configured or user-chosen name never starts with one.
var ReservedDatabasePrefixes = []string{"ob-test-", "ob-restore-", "odooboat_template"}

// ValidDatabaseName applies Odoo's name rule only; reserved prefixes pass.
func ValidDatabaseName(name string) bool { return databaseNameRe.MatchString(name) }

// SystemDatabase reports whether name is a database that PostgreSQL creates
// in every cluster, which holds no dataset.
func SystemDatabase(name string) bool {
	return name == "postgres" || name == "template0" || name == "template1"
}

// ReservedDatabasePrefix returns the reserved prefix name starts with, or "".
func ReservedDatabasePrefix(name string) string {
	for _, prefix := range ReservedDatabasePrefixes {
		if strings.HasPrefix(name, prefix) {
			return prefix
		}
	}
	return ""
}

// moduleNameRe is the shape of an Odoo module (technical) name.
var moduleNameRe = regexp.MustCompile(`^[a-z0-9_]+$`)

// ModuleNameRule is the rule as error messages state it.
const ModuleNameRule = `^[a-z0-9_]+$`

// ValidModuleName reports whether name can name an Odoo module.
func ValidModuleName(name string) bool { return moduleNameRe.MatchString(name) }

var countryRe = regexp.MustCompile(`^[A-Za-z]{2}$`)

// ValidCountry reports whether code has the shape of a country code; Odoo
// checks that it exists.
func ValidCountry(code string) bool { return countryRe.MatchString(code) }

// validateDatabase checks an authored database section.
func validateDatabase(c *collector, ref docRef, authored string, settings *DatabaseSettings) {
	if settings == nil {
		return
	}
	validateDatabaseCreate(c, ref, authored+".create", settings.Create)
	if settings.Name == nil {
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

// validateDatabaseCreate checks an authored create mapping. That a name
// exists is checked on the resolved configuration, since the two may come
// from different layers.
func validateDatabaseCreate(c *collector, ref docRef, authored string, create *DatabaseCreate) {
	if create == nil {
		return
	}
	for i, m := range create.Modules {
		if !ValidModuleName(m) {
			c.addField(ErrAuthored, FieldDatabaseCreate, ref.ref(authored+".modules["+strconv.Itoa(i)+"]"),
				"module names must match "+ModuleNameRule, m, "")
		}
	}
	if create.Country != nil && !ValidCountry(*create.Country) {
		c.addField(ErrAuthored, FieldDatabaseCreate, ref.ref(authored+".country"),
			"country must be two letters, such as BE", *create.Country, "")
	}
	validateSecretRef(c, ref, FieldDatabaseCreate, authored+".password", create.Password, "password")
}
