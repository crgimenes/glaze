package core

import "testing"

func TestResolvePreferDark(t *testing.T) {
	cases := []struct {
		name string
		st   linuxThemeState
		want bool
	}{
		{
			name: "portal prefer dark overrides light gtk theme",
			st: linuxThemeState{
				hasPortal:  true,
				portalPref: colorSchemePreferDark,
				gtkTheme:   "Mint-Y-Aqua",
			},
			want: true,
		},
		{
			name: "portal prefer light overrides dark gtk theme",
			st: linuxThemeState{
				hasPortal:  true,
				portalPref: colorSchemePreferLight,
				gtkTheme:   "Adwaita-dark",
			},
			want: false,
		},
		{
			name: "portal no-preference falls back to gsettings prefer-dark",
			st: linuxThemeState{
				hasPortal:   true,
				portalPref:  colorSchemeNoPreference,
				hasGSScheme: true,
				gsPref:      colorSchemePreferDark,
				gtkTheme:    "Mint-Y-Aqua",
			},
			want: true,
		},
		{
			name: "portal no-preference and default gsettings checks dark gtk theme",
			st: linuxThemeState{
				hasPortal:   true,
				portalPref:  colorSchemeNoPreference,
				hasGSScheme: true,
				gsPref:      colorSchemeNoPreference,
				gtkTheme:    "Mint-Y-Dark-Aqua",
			},
			want: true,
		},
		{
			name: "portal no-preference and default gsettings with light theme is light",
			st: linuxThemeState{
				hasPortal:   true,
				portalPref:  colorSchemeNoPreference,
				hasGSScheme: true,
				gsPref:      colorSchemeNoPreference,
				gtkTheme:    "Mint-Y-Aqua",
			},
			want: false,
		},
		{
			name: "no portal uses gsettings prefer-dark",
			st: linuxThemeState{
				hasGSScheme: true,
				gsPref:      colorSchemePreferDark,
			},
			want: true,
		},
		{
			name: "no preference keeps a dark GtkSettings baseline",
			st: linuxThemeState{
				hasPortal:   true,
				portalPref:  colorSchemeNoPreference,
				gtkTheme:    "Adwaita",
				initialDark: true,
			},
			want: true,
		},
		{
			name: "explicit light overrides a dark GtkSettings baseline",
			st: linuxThemeState{
				hasPortal:   true,
				portalPref:  colorSchemePreferLight,
				initialDark: true,
			},
			want: false,
		},
		{
			name: "no portal uses gsettings theme fallback when gtkTheme empty",
			st: linuxThemeState{
				gsTheme: "Breeze-Dark",
			},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolvePreferDark(tc.st)
			if got != tc.want {
				t.Fatalf("resolvePreferDark(%+v) = %v, want %v", tc.st, got, tc.want)
			}
		})
	}
}

func TestParseGSettingsColorScheme(t *testing.T) {
	got := parseGSettingsColorScheme("prefer-dark")
	if got != colorSchemePreferDark {
		t.Fatalf("prefer-dark = %v, want %v", got, colorSchemePreferDark)
	}
	got = parseGSettingsColorScheme("prefer-light")
	if got != colorSchemePreferLight {
		t.Fatalf("prefer-light = %v, want %v", got, colorSchemePreferLight)
	}
	got = parseGSettingsColorScheme("default")
	if got != colorSchemeNoPreference {
		t.Fatalf("default = %v, want %v", got, colorSchemeNoPreference)
	}
}

func TestThemeNameLooksDark(t *testing.T) {
	dark := []string{"Adwaita-dark", "Adwaita:dark", "Breeze-Dark", "Mint-Y-Dark-Aqua", "Yaru-dark"}
	for _, name := range dark {
		if !themeNameLooksDark(name) {
			t.Errorf("themeNameLooksDark(%q) = false, want true", name)
		}
	}
	light := []string{"", "Adwaita", "Mint-Y-Aqua", "Arc-Darker", "Yaru"}
	for _, name := range light {
		if themeNameLooksDark(name) {
			t.Errorf("themeNameLooksDark(%q) = true, want false", name)
		}
	}
}
