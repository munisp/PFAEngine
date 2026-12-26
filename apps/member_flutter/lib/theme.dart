import 'package:flutter/cupertino.dart'
    show CupertinoPageTransitionsBuilder;
import 'package:flutter/material.dart';

/// PFAEngine mobile design tokens.
///
/// Mirrors the member PWA palette (apps/member-pwa/src/index.css) — a warm,
/// low-saturation neutral ramp with a terracotta accent — with one
/// deliberate deviation: secondary text uses `muted` = #6F675C instead of
/// the PWA's #8A8177. On the warm background #F7F4EE the PWA value only
/// reaches a 3.5:1 contrast ratio (fails WCAG AA for body text); #6F675C
/// reaches 5.1:1. All other color pairs used for text were verified to
/// pass WCAG AA (>= 4.5:1):
///
///   ink    #2E2A24 on bg #F7F4EE        13.0:1
///   muted  #6F675C on bg #F7F4EE         5.1:1
///   accent #A65A3A on bg #F7F4EE         4.6:1
///   accent #A65A3A on surface #FFFFFF    5.1:1
///   ok     #5E7B5A on surface #FFFFFF    4.7:1
///   (dark) ink   #EDE7DF on bg #1B1815  14.4:1
///   (dark) muted #A99E91 on bg #1B1815   6.7:1
///   (dark) accent #E09A78 on bg #1B1815  7.6:1
///
/// Tenant white-labelling (PLT-14) still flows through
/// [TenantTheme.materialTheme], which calls [buildLightTheme] /
/// [buildDarkTheme] with the tenant seed color.
class AppColors {
  AppColors._();

  // ---- light (default tenant, mirrors the PWA) ----
  static const lightBg = Color(0xFFF7F4EE);
  static const lightSurface = Color(0xFFFFFFFF);
  static const lightInk = Color(0xFF2E2A24);
  static const lightMuted = Color(0xFF6F675C); // AA-safe (see header)
  static const lightAccent = Color(0xFFA65A3A);
  static const lightAccentSoft = Color(0xFFF3E9E0);
  static const lightBorder = Color(0xFFE7E0D5);
  static const lightOk = Color(0xFF5E7B5A);
  static const lightWarn = Color(0xFFA85B32);

  // ---- dark ----
  static const darkBg = Color(0xFF1B1815);
  static const darkSurface = Color(0xFF26221E);
  static const darkInk = Color(0xFFEDE7DF);
  static const darkMuted = Color(0xFFA99E91);
  static const darkAccent = Color(0xFFE09A78);
  static const darkAccentSoft = Color(0xFF3A2E26);
  static const darkBorder = Color(0xFF3D362E);
  static const darkOk = Color(0xFF8FBF8F);
  static const darkWarn = Color(0xFFE0996E);

  /// Success/warning pair for the current brightness.
  static Color ok(BuildContext context) =>
      Theme.of(context).brightness == Brightness.dark ? darkOk : lightOk;
  static Color warn(BuildContext context) =>
      Theme.of(context).brightness == Brightness.dark ? darkWarn : lightWarn;
}

/// Spacing scale (4dp base, matches the PWA's generous whitespace).
class AppSpacing {
  AppSpacing._();
  static const double x1 = 4;
  static const double x2 = 8;
  static const double x3 = 12;
  static const double x4 = 16;
  static const double x5 = 20;
  static const double x6 = 24;
  static const double x8 = 32;
  static const double x10 = 40;

  /// Standard page padding for every screen.
  static const page = EdgeInsets.all(x4);
}

/// Corner radius scale (PWA cards use 1.25rem = 20dp).
class AppRadius {
  AppRadius._();
  static const double sm = 8;
  static const double md = 12;
  static const double lg = 20;
  static const BorderRadius card = BorderRadius.all(Radius.circular(lg));
}

/// Motion durations and curves. Fast feedback for taps, medium for state
/// changes, slow for route-level transitions.
class AppMotion {
  AppMotion._();
  static const Duration fast = Duration(milliseconds: 150);
  static const Duration medium = Duration(milliseconds: 300);
  static const Duration slow = Duration(milliseconds: 500);
  static const Curve standard = Curves.easeOutCubic;
  static const Curve emphasized = Curves.easeInOutCubic;
}

/// Accessible text scale clamp: the app honours OS font scaling within
/// [minTextScale, maxTextScale] so layouts with fixed-height rows never
/// clip, while low-vision users still get meaningfully larger text.
const double minTextScale = 0.85;
const double maxTextScale = 1.30;

/// Wraps [child] in a MediaQuery whose textScaler is clamped to the
/// accessible range. Applied once at the app root (MaterialApp.builder).
Widget clampTextScaler(BuildContext context, Widget child) {
  final mq = MediaQuery.of(context);
  return MediaQuery(
    data: mq.copyWith(
      textScaler: mq.textScaler.clamp(
        minScaleFactor: minTextScale,
        maxScaleFactor: maxTextScale,
      ),
    ),
    child: child,
  );
}

ThemeData _base(ColorScheme scheme) {
  return ThemeData(
    useMaterial3: true,
    colorScheme: scheme,
    scaffoldBackgroundColor: scheme.surface,
    // Minimum 48dp touch targets on the primary button family.
    filledButtonTheme: FilledButtonThemeData(
      style: FilledButton.styleFrom(
        minimumSize: const Size(64, 48),
        textStyle: const TextStyle(fontWeight: FontWeight.w600),
      ),
    ),
    elevatedButtonTheme: ElevatedButtonThemeData(
      style: ElevatedButton.styleFrom(minimumSize: const Size(64, 48)),
    ),
    textButtonTheme: TextButtonThemeData(
      style: TextButton.styleFrom(minimumSize: const Size(48, 48)),
    ),
    cardTheme: CardThemeData(
      clipBehavior: Clip.antiAlias,
      shape: const RoundedRectangleBorder(borderRadius: AppRadius.card),
      margin: const EdgeInsets.only(bottom: AppSpacing.x3),
    ),
    inputDecorationTheme: InputDecorationTheme(
      border: OutlineInputBorder(
        borderRadius: BorderRadius.circular(AppRadius.md),
      ),
      contentPadding: const EdgeInsets.symmetric(
          horizontal: AppSpacing.x4, vertical: AppSpacing.x3),
    ),
    listTileTheme: const ListTileThemeData(
      minVerticalPadding: AppSpacing.x2,
    ),
    // Route transitions: zoom/fade on Android & desktop (M3 default),
    // native swipe-back on Apple platforms.
    pageTransitionsTheme: const PageTransitionsTheme(builders: {
      TargetPlatform.android: ZoomPageTransitionsBuilder(),
      TargetPlatform.iOS: CupertinoPageTransitionsBuilder(),
      TargetPlatform.macOS: CupertinoPageTransitionsBuilder(),
      TargetPlatform.linux: ZoomPageTransitionsBuilder(),
      TargetPlatform.windows: ZoomPageTransitionsBuilder(),
    }),
    visualDensity: VisualDensity.standard,
  );
}

/// Light theme for a tenant seed color with the warm PWA surface.
ThemeData buildLightTheme({Color seed = AppColors.lightAccent}) {
  final scheme = ColorScheme.fromSeed(
    seedColor: seed,
    brightness: Brightness.light,
  ).copyWith(
    surface: AppColors.lightBg,
    surfaceContainerLowest: AppColors.lightSurface,
    onSurfaceVariant: AppColors.lightMuted,
    outline: AppColors.lightBorder,
  );
  return _base(scheme);
}

/// Dark theme for a tenant seed color with the warm charcoal surface.
ThemeData buildDarkTheme({Color seed = AppColors.lightAccent}) {
  final scheme = ColorScheme.fromSeed(
    seedColor: seed,
    brightness: Brightness.dark,
  ).copyWith(
    surface: AppColors.darkBg,
    surfaceContainerLowest: AppColors.darkSurface,
    onSurfaceVariant: AppColors.darkMuted,
    outline: AppColors.darkBorder,
  );
  return _base(scheme);
}
