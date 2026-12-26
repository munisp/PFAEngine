import 'package:flutter/services.dart';

/// Central haptic feedback. Every success/selection feedback goes through
/// here so the "Haptic feedback" toggle in Settings can switch it off for
/// the whole app (accessibility — some members find haptics distracting
/// or use assistive switches).
///
/// Gate logic is deliberately trivial and pure ([shouldVibrate]) so it is
/// unit-testable without a device.
class Haptics {
  Haptics._();

  /// Set by AppSettings when the user preference loads/changes.
  static bool enabled = true;

  /// Pure gate: vibrate only when the member has not opted out.
  static bool shouldVibrate({bool? settingEnabled}) =>
      settingEnabled ?? enabled;

  /// Light tap for successful confirmations (payment initiated, saved).
  static void success({bool? settingEnabled}) {
    if (shouldVibrate(settingEnabled: settingEnabled)) {
      HapticFeedback.lightImpact();
    }
  }

  /// Subtle tick for selections (chips, tab switches).
  static void select({bool? settingEnabled}) {
    if (shouldVibrate(settingEnabled: settingEnabled)) {
      HapticFeedback.selectionClick();
    }
  }

  /// Heavier nudge for destructive/irreversible confirmations.
  static void warning({bool? settingEnabled}) {
    if (shouldVibrate(settingEnabled: settingEnabled)) {
      HapticFeedback.mediumImpact();
    }
  }
}
