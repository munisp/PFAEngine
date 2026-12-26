import 'package:flutter/material.dart';

import '../theme.dart';

/// Per-tenant white-label theming (PLT-14) — maps tenant branding config
/// (colors, logo, app name) onto Flutter widget themes. The visual tokens
/// (spacing, radius, motion, warm surfaces) live in lib/theme.dart; the
/// tenant only injects its brand colors and name.
class TenantTheme {
  final String appName;
  final Color primary;
  final Color secondary;
  final String? logoUrl;

  const TenantTheme({required this.appName, required this.primary, required this.secondary, this.logoUrl});

  factory TenantTheme.demo() => const TenantTheme(
        appName: 'Demo PFA',
        primary: Color(0xFFA65A3A),
        secondary: Color(0xFF5E7B5A),
      );

  factory TenantTheme.fromJson(Map<String, dynamic> json) => TenantTheme(
        appName: json['app_name'] ?? 'PFA',
        primary: Color(int.parse((json['primary'] ?? '#A65A3A').substring(1), radix: 16) + 0xFF000000),
        secondary: Color(int.parse((json['secondary'] ?? '#5E7B5A').substring(1), radix: 16) + 0xFF000000),
        logoUrl: json['logo_url'],
      );

  ThemeData materialTheme() => buildLightTheme(seed: primary);

  ThemeData materialDarkTheme() => buildDarkTheme(seed: primary);
}
