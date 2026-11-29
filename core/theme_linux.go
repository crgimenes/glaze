// Desktop color-scheme synchronization on Linux.
//
// Plain GTK3 and GTK4 (without libadwaita) do not read the freedesktop portal
// org.freedesktop.appearance.color-scheme setting, and WebKitGTK evaluates CSS
// @media (prefers-color-scheme: ...) from GtkSettings'
// gtk-application-prefer-dark-theme and gtk-theme-name properties. On modern
// desktops (GNOME 42+, KDE Plasma, etc.) toggling Dark/Light updates the
// portal and GSettings while leaving GtkSettings untouched, keeping WebKitGTK
// stuck in light mode.
//
// This file mirrors the desktop preference into GtkSettings'
// gtk-application-prefer-dark-theme property at startup and on live changes.

package core

import (
	"os"
	"strings"
	"sync"

	"github.com/ebitengine/purego"
)

type colorSchemePref int

const (
	colorSchemeNoPreference colorSchemePref = 0
	colorSchemePreferDark   colorSchemePref = 1
	colorSchemePreferLight  colorSchemePref = 2

	gTypeBoolean uintptr = 5 << 2  // G_TYPE_BOOLEAN
	gTypeString  uintptr = 16 << 2 // G_TYPE_STRING

	gBusTypeSession = 2
	// DO_NOT_LOAD_PROPERTIES | DO_NOT_AUTO_START_AT_CONSTRUCTION: avoid
	// blocking construction when the portal is absent.
	gDBusProxyFlagsThemeSync = (1 << 0) | (1 << 4)
	portalCallTimeoutMsec    = 500
)

// gValue mirrors the size and alignment of GLib's GValue (GType + 2-word
// data union). Only ever passed by pointer (*gValue) to g_value_* and
// g_object_*_property.
type gValue [3]uint64

type linuxThemeState struct {
	hasPortal   bool
	portalPref  colorSchemePref
	hasGSScheme bool
	gsPref      colorSchemePref
	gsTheme     string
	gtkTheme    string
}

var (
	colorSchemeOnce sync.Once

	gtkSettingsGetDefault func() uintptr
	gObjectGetProperty    func(obj uintptr, name string, val *gValue)
	gObjectSetProperty    func(obj uintptr, name string, val *gValue)
	gValueInit            func(val *gValue, gType uintptr) uintptr
	gValueUnset           func(val *gValue)
	gValueSetBoolean      func(val *gValue, v bool)
	gValueGetBoolean      func(val *gValue) bool
	gValueGetString       func(val *gValue) uintptr

	gErrorFree            func(err uintptr)
	gVariantNewString     func(s string) uintptr
	gVariantNewTuple      func(children *uintptr, n uintptr) uintptr
	gVariantGetChildValue func(v uintptr, index uintptr) uintptr
	gVariantGetVariant    func(v uintptr) uintptr
	gVariantGetUint32     func(v uintptr) uint32
	gVariantGetString     func(v uintptr, length uintptr) uintptr
	gVariantNChildren     func(v uintptr) uintptr
	gVariantIsOfType      func(v uintptr, typ string) bool
	gVariantUnref         func(v uintptr)

	gDBusProxyNewForBusSync         func(busType, flags int, info uintptr, name, objectPath, ifaceName string, cancellable uintptr, errOut *uintptr) uintptr
	gDBusProxyCallSync              func(proxy uintptr, method string, params uintptr, flags, timeoutMsec int, cancellable uintptr, errOut *uintptr) uintptr
	gSettingsSchemaSourceGetDefault func() uintptr
	gSettingsSchemaSourceLookup     func(source uintptr, schemaID string, recursive bool) uintptr
	gSettingsSchemaHasKey           func(schema uintptr, name string) bool
	gSettingsSchemaUnref            func(schema uintptr)
	gSettingsNew                    func(schemaID string) uintptr
	gSettingsGetString              func(settings uintptr, key string) uintptr

	// Kept alive in package globals so callback trampolines are never collected
	// and GtkSettings remains accessible on signal callbacks.
	themeGtkSettings    uintptr
	themePortalSignalFn uintptr
	themeGSSignalFn     uintptr
	themeGtkNotifyFn    uintptr

	themeState    linuxThemeState
	themeApplying bool
)

// syncColorScheme binds the desktop color-scheme preference to GtkSettings once
// per process. Must be called on the GTK UI thread after gtkInit succeeds.
func syncColorScheme() {
	// Respect an explicit GTK_THEME override from the user's environment.
	if os.Getenv("GTK_THEME") != "" {
		return
	}
	colorSchemeOnce.Do(initColorSchemeSync)
}

func initColorSchemeSync() {
	purego.RegisterLibFunc(&gtkSettingsGetDefault, gtkLib, "gtk_settings_get_default")
	purego.RegisterLibFunc(&gObjectGetProperty, gobjectLib, "g_object_get_property")
	purego.RegisterLibFunc(&gObjectSetProperty, gobjectLib, "g_object_set_property")
	purego.RegisterLibFunc(&gValueInit, gobjectLib, "g_value_init")
	purego.RegisterLibFunc(&gValueUnset, gobjectLib, "g_value_unset")
	purego.RegisterLibFunc(&gValueSetBoolean, gobjectLib, "g_value_set_boolean")
	purego.RegisterLibFunc(&gValueGetBoolean, gobjectLib, "g_value_get_boolean")
	purego.RegisterLibFunc(&gValueGetString, gobjectLib, "g_value_get_string")
	purego.RegisterLibFunc(&gErrorFree, glibLib, "g_error_free")

	themeGtkSettings = gtkSettingsGetDefault()
	if themeGtkSettings == 0 {
		return
	}

	themeGtkNotifyFn = purego.NewCallback(func(settings, pspec, data uintptr) uintptr {
		if themeApplying {
			return 0
		}
		themeState.gtkTheme = readGtkThemeName(themeGtkSettings)
		applyResolvedTheme()
		return 0
	})
	gSignalConnectData(themeGtkSettings, "notify::gtk-theme-name", themeGtkNotifyFn, 0, 0, 0)
	themeState.gtkTheme = readGtkThemeName(themeGtkSettings)

	gio, err := openFirst("libgio-2.0.so.0")
	if err == nil {
		initPortalAndGSettings(gio)
	}

	applyResolvedTheme()
}

func initPortalAndGSettings(gio uintptr) {
	purego.RegisterLibFunc(&gVariantNewString, glibLib, "g_variant_new_string")
	purego.RegisterLibFunc(&gVariantNewTuple, glibLib, "g_variant_new_tuple")
	purego.RegisterLibFunc(&gVariantGetChildValue, glibLib, "g_variant_get_child_value")
	purego.RegisterLibFunc(&gVariantGetVariant, glibLib, "g_variant_get_variant")
	purego.RegisterLibFunc(&gVariantGetUint32, glibLib, "g_variant_get_uint32")
	purego.RegisterLibFunc(&gVariantGetString, glibLib, "g_variant_get_string")
	purego.RegisterLibFunc(&gVariantNChildren, glibLib, "g_variant_n_children")
	purego.RegisterLibFunc(&gVariantIsOfType, glibLib, "g_variant_is_of_type")
	purego.RegisterLibFunc(&gVariantUnref, glibLib, "g_variant_unref")

	purego.RegisterLibFunc(&gDBusProxyNewForBusSync, gio, "g_dbus_proxy_new_for_bus_sync")
	purego.RegisterLibFunc(&gDBusProxyCallSync, gio, "g_dbus_proxy_call_sync")
	purego.RegisterLibFunc(&gSettingsSchemaSourceGetDefault, gio, "g_settings_schema_source_get_default")
	purego.RegisterLibFunc(&gSettingsSchemaSourceLookup, gio, "g_settings_schema_source_lookup")
	purego.RegisterLibFunc(&gSettingsSchemaHasKey, gio, "g_settings_schema_has_key")
	purego.RegisterLibFunc(&gSettingsSchemaUnref, gio, "g_settings_schema_unref")
	purego.RegisterLibFunc(&gSettingsNew, gio, "g_settings_new")
	purego.RegisterLibFunc(&gSettingsGetString, gio, "g_settings_get_string")

	initPortalWatcher()
	initGSettingsWatcher()
}

func initPortalWatcher() {
	var gerr uintptr
	proxy := gDBusProxyNewForBusSync(
		gBusTypeSession,
		gDBusProxyFlagsThemeSync,
		0,
		"org.freedesktop.portal.Desktop",
		"/org/freedesktop/portal/desktop",
		"org.freedesktop.portal.Settings",
		0,
		&gerr,
	)
	if gerr != 0 {
		gErrorFree(gerr)
	}
	if proxy == 0 {
		return
	}

	pref, ok := readPortalColorScheme(proxy)
	if ok {
		themeState.hasPortal = true
		themeState.portalPref = pref
	}

	// void (*g_signal)(GDBusProxy*, gchar* sender, gchar* signal, GVariant* params, gpointer)
	themePortalSignalFn = purego.NewCallback(func(p, sender, signal, params, data uintptr) uintptr {
		if cstr(signal) != "SettingChanged" || params == 0 {
			return 0
		}
		if gVariantNChildren(params) < 3 {
			return 0
		}
		nsVar := gVariantGetChildValue(params, 0)
		keyVar := gVariantGetChildValue(params, 1)
		valVar := gVariantGetChildValue(params, 2)
		ns := cstr(gVariantGetString(nsVar, 0))
		key := cstr(gVariantGetString(keyVar, 0))
		gVariantUnref(nsVar)
		gVariantUnref(keyVar)

		if ns == "org.freedesktop.appearance" && key == "color-scheme" {
			pref, ok := unwrapPortalUint32(valVar)
			if ok {
				themeState.hasPortal = true
				themeState.portalPref = pref
				applyResolvedTheme()
			}
			return 0
		}
		gVariantUnref(valVar)
		return 0
	})
	gSignalConnectData(proxy, "g-signal", themePortalSignalFn, 0, 0, 0)
}

func readPortalColorScheme(proxy uintptr) (colorSchemePref, bool) {
	// ReadOne was added in portal Settings v2; fall back to v1 Read.
	for _, method := range []string{"ReadOne", "Read"} {
		children := [2]uintptr{
			gVariantNewString("org.freedesktop.appearance"),
			gVariantNewString("color-scheme"),
		}
		params := gVariantNewTuple(&children[0], 2)
		var gerr uintptr
		reply := gDBusProxyCallSync(proxy, method, params, 0, portalCallTimeoutMsec, 0, &gerr)
		if gerr != 0 {
			gErrorFree(gerr)
		}
		if reply == 0 {
			continue
		}
		if gVariantNChildren(reply) < 1 {
			gVariantUnref(reply)
			continue
		}
		first := gVariantGetChildValue(reply, 0)
		gVariantUnref(reply)
		pref, ok := unwrapPortalUint32(first)
		if ok {
			return pref, true
		}
	}
	return colorSchemeNoPreference, false
}

// unwrapPortalUint32 consumes v, unwrapping any nested variant ("v") wrappers,
// and returns the uint32 preference when present.
func unwrapPortalUint32(v uintptr) (colorSchemePref, bool) {
	for v != 0 && gVariantIsOfType(v, "v") {
		inner := gVariantGetVariant(v)
		gVariantUnref(v)
		v = inner
	}
	if v == 0 {
		return colorSchemeNoPreference, false
	}
	defer gVariantUnref(v)
	if !gVariantIsOfType(v, "u") {
		return colorSchemeNoPreference, false
	}
	return colorSchemePref(gVariantGetUint32(v)), true
}

func initGSettingsWatcher() {
	source := gSettingsSchemaSourceGetDefault()
	if source == 0 {
		return
	}
	// g_settings_new aborts the process if the schema is missing, so look it up first.
	schema := gSettingsSchemaSourceLookup(source, "org.gnome.desktop.interface", true)
	if schema == 0 {
		return
	}
	hasScheme := gSettingsSchemaHasKey(schema, "color-scheme")
	hasTheme := gSettingsSchemaHasKey(schema, "gtk-theme")
	gSettingsSchemaUnref(schema)
	if !hasScheme && !hasTheme {
		return
	}

	gs := gSettingsNew("org.gnome.desktop.interface")
	if gs == 0 {
		return
	}
	themeState.hasGSScheme = hasScheme

	refreshGSettings := func() {
		if hasScheme {
			themeState.gsPref = parseGSettingsColorScheme(readGSettingsString(gs, "color-scheme"))
		}
		if hasTheme {
			themeState.gsTheme = readGSettingsString(gs, "gtk-theme")
		}
	}
	refreshGSettings()

	themeGSSignalFn = purego.NewCallback(func(settings, key, data uintptr) uintptr {
		k := cstr(key)
		if k != "color-scheme" && k != "gtk-theme" {
			return 0
		}
		refreshGSettings()
		applyResolvedTheme()
		return 0
	})
	gSignalConnectData(gs, "changed", themeGSSignalFn, 0, 0, 0)
}

func readGSettingsString(gs uintptr, key string) string {
	cs := gSettingsGetString(gs, key)
	if cs == 0 {
		return ""
	}
	s := cstr(cs)
	gFree(cs)
	return s
}

func readGtkThemeName(settings uintptr) string {
	var val gValue
	gValueInit(&val, gTypeString)
	gObjectGetProperty(settings, "gtk-theme-name", &val)
	s := cstr(gValueGetString(&val))
	gValueUnset(&val)
	return s
}

func applyResolvedTheme() {
	if themeGtkSettings == 0 {
		return
	}
	wantDark := resolvePreferDark(themeState)

	var cur gValue
	gValueInit(&cur, gTypeBoolean)
	gObjectGetProperty(themeGtkSettings, "gtk-application-prefer-dark-theme", &cur)
	isDark := gValueGetBoolean(&cur)
	gValueUnset(&cur)
	if isDark == wantDark {
		return
	}

	themeApplying = true
	defer func() { themeApplying = false }()

	var next gValue
	gValueInit(&next, gTypeBoolean)
	gValueSetBoolean(&next, wantDark)
	gObjectSetProperty(themeGtkSettings, "gtk-application-prefer-dark-theme", &next)
	gValueUnset(&next)
}

func resolvePreferDark(st linuxThemeState) bool {
	if st.hasPortal {
		switch st.portalPref {
		case colorSchemePreferDark:
			return true
		case colorSchemePreferLight:
			return false
		}
	}
	if st.hasGSScheme {
		switch st.gsPref {
		case colorSchemePreferDark:
			return true
		case colorSchemePreferLight:
			return false
		}
	}
	if st.gtkTheme != "" {
		return themeNameLooksDark(st.gtkTheme)
	}
	return themeNameLooksDark(st.gsTheme)
}

func parseGSettingsColorScheme(v string) colorSchemePref {
	switch strings.TrimSpace(strings.ToLower(v)) {
	case "prefer-dark":
		return colorSchemePreferDark
	case "prefer-light":
		return colorSchemePreferLight
	default:
		return colorSchemeNoPreference
	}
}

func themeNameLooksDark(name string) bool {
	lower := strings.TrimSpace(strings.ToLower(name))
	if lower == "" {
		return false
	}
	return strings.HasSuffix(lower, "-dark") ||
		strings.HasSuffix(lower, ":dark") ||
		strings.Contains(lower, "-dark-")
}
