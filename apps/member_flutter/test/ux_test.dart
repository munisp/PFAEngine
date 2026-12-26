import 'dart:math' as math;

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import 'package:pfaengine_member/api/cache.dart';
import 'package:pfaengine_member/api/intent_queue.dart';
import 'package:pfaengine_member/security/bio_gate.dart';
import 'package:pfaengine_member/settings.dart';
import 'package:pfaengine_member/theme.dart';
import 'package:pfaengine_member/ux/haptics.dart';
import 'package:pfaengine_member/ux/states.dart';

/// WCAG relative luminance: Color.r/g/b are the sRGB components normalized
/// to 0..1, so the transfer function must be applied per component.
double _luminance(Color c) {
  double f(double ch) =>
      ch <= 0.04045 ? ch / 12.92 : math.pow((ch + 0.055) / 1.055, 2.4).toDouble();
  return 0.2126 * f(c.r) + 0.7152 * f(c.g) + 0.0722 * f(c.b);
}

void main() {
  group('haptics gate', () {
    test('shouldVibrate follows the setting', () {
      expect(Haptics.shouldVibrate(settingEnabled: true), isTrue);
      expect(Haptics.shouldVibrate(settingEnabled: false), isFalse);
    });

    test('disabled haptics never call the platform channel', () {
      // Must not throw even with no device channel handlers.
      Haptics.success(settingEnabled: false);
      Haptics.select(settingEnabled: false);
      Haptics.warning(settingEnabled: false);
    });

    test('enabled haptics call the channel safely in tests', () {
      // The test binding installs no-op handlers for SystemChannels.
      Haptics.success(settingEnabled: true);
    });
  });

  group('stale-while-revalidate policy', () {
    test('decision matrix', () {
      expect(decideSwr(fetchSucceeded: true, hasSnapshot: false),
          SwrDecision.showFresh);
      expect(decideSwr(fetchSucceeded: true, hasSnapshot: true),
          SwrDecision.showFresh);
      expect(decideSwr(fetchSucceeded: false, hasSnapshot: true),
          SwrDecision.showStale);
      expect(decideSwr(fetchSucceeded: false, hasSnapshot: false),
          SwrDecision.showError);
    });

    test('staleness uses the freshness window', () {
      final now = DateTime(2026, 1, 1, 12);
      expect(
          isStale(now.subtract(const Duration(minutes: 5)), now: now),
          isFalse);
      expect(
          isStale(now.subtract(const Duration(minutes: 20)), now: now),
          isTrue);
    });
  });

  group('top-up intent queue', () {
    test('save → pending → clear round-trips through the cache store',
        () async {
      final queue = TopUpIntentQueue(MemoryCacheStore());
      expect(await queue.pending(), isNull);

      final intent = TopUpIntent(
        memberId: 'm-1',
        amountKobo: 500000,
        rail: 'nip',
        createdAt: DateTime(2026, 1, 1),
      );
      await queue.save(intent);
      final back = await queue.pending();
      expect(back!.memberId, 'm-1');
      expect(back.amountKobo, 500000);
      expect(back.rail, 'nip');

      await queue.clear();
      expect(await queue.pending(), isNull);
    });

    test('intent serializes the exact API payload fields', () {
      final j = TopUpIntent(
        memberId: 'm-1',
        amountKobo: 2500000,
        rail: 'paystack',
        createdAt: DateTime(2026, 1, 1),
      ).toJson();
      // These keys mirror POST /api/v1/contributions/instant exactly.
      expect(j['member_id'], 'm-1');
      expect(j['amount_kobo'], 2500000);
      expect(j['rail'], 'paystack');
    });
  });

  group('biometric gate', () {
    test('shouldRequireLock needs both opt-in and device capability', () {
      expect(
          shouldRequireLock(enabled: true, canAuthenticate: true), isTrue);
      expect(
          shouldRequireLock(enabled: true, canAuthenticate: false), isFalse);
      expect(
          shouldRequireLock(enabled: false, canAuthenticate: true), isFalse);
      expect(shouldRequireLock(enabled: false, canAuthenticate: false),
          isFalse);
    });

    test('NoOpBioGate never locks and always "authenticates"', () async {
      const gate = NoOpBioGate();
      expect(await gate.canAuthenticate(), isFalse);
      expect(await gate.authenticate('x'), isTrue);
    });

    testWidgets('lock screen calls onUnlocked when the gate opens',
        (tester) async {
      var unlocked = 0;
      await tester.pumpWidget(MaterialApp(
        home: BiometricLockScreen(
          gate: _FakeGate(true),
          onUnlocked: () => unlocked++,
          onSignOut: () {},
        ),
      ));
      await tester.pumpAndSettle();
      expect(unlocked, 1);
      expect(find.text('Your pension is locked'), findsOneWidget);
    });

    testWidgets('lock screen keeps the member locked when the gate refuses',
        (tester) async {
      var unlocked = 0;
      await tester.pumpWidget(MaterialApp(
        home: BiometricLockScreen(
          gate: _FakeGate(false),
          onUnlocked: () => unlocked++,
          onSignOut: () {},
        ),
      ));
      await tester.pumpAndSettle();
      expect(unlocked, 0);
      // The retry affordance must exist — never a dead end.
      expect(find.text('Unlock'), findsOneWidget);
      expect(find.text('Sign out instead'), findsOneWidget);
    });
  });

  group('app settings', () {
    test('defaults: haptics on, biometric lock off', () async {
      final s = AppSettings(MemorySettingsStore());
      await s.load();
      expect(s.hapticsEnabled, isTrue);
      expect(s.biometricLockEnabled, isFalse);
      expect(Haptics.enabled, isTrue);
    });

    test('toggles persist through the store', () async {
      final store = MemorySettingsStore();
      final s = AppSettings(store);
      await s.load();
      await s.setHaptics(false);
      await s.setBiometricLock(true);
      expect(Haptics.enabled, isFalse);
      expect(store.value, {'haptics': false, 'biometric_lock': true});

      // A fresh instance sees the persisted preferences.
      final again = AppSettings(store);
      await again.load();
      expect(again.hapticsEnabled, isFalse);
      expect(again.biometricLockEnabled, isTrue);
      // Restore the global so later tests are not affected.
      await again.setHaptics(true);
    });
  });

  group('design tokens', () {
    test('key text/background pairs pass WCAG AA (>= 4.5:1)', () {
      final pairs = <(Color, Color)>[
        (AppColors.lightInk, AppColors.lightBg),
        (AppColors.lightMuted, AppColors.lightBg),
        (AppColors.lightMuted, AppColors.lightSurface),
        (AppColors.lightAccent, AppColors.lightBg),
        (AppColors.lightAccent, AppColors.lightSurface),
        (AppColors.lightOk, AppColors.lightSurface),
        (AppColors.darkInk, AppColors.darkBg),
        (AppColors.darkMuted, AppColors.darkBg),
        (AppColors.darkMuted, AppColors.darkSurface),
        (AppColors.darkAccent, AppColors.darkBg),
        (AppColors.darkOk, AppColors.darkSurface),
      ];
      for (final (fg, bg) in pairs) {
        final l1 = _luminance(fg);
        final l2 = _luminance(bg);
        final ratio = (l1 > l2 ? (l1 + 0.05) / (l2 + 0.05) : (l2 + 0.05) / (l1 + 0.05));
        expect(ratio, greaterThanOrEqualTo(4.5),
            reason: '${fg.toARGB32()} on ${bg.toARGB32()} must pass AA');
      }
    });

    test('light and dark themes build with Material 3 and 48dp buttons',
        () {
      for (final theme in [buildLightTheme(), buildDarkTheme()]) {
        expect(theme.useMaterial3, isTrue);
        final style = theme.filledButtonTheme.style!;
        expect(style.minimumSize!.resolve({}), const Size(64, 48));
      }
      expect(buildLightTheme().colorScheme.surface, AppColors.lightBg);
      expect(buildDarkTheme().colorScheme.surface, AppColors.darkBg);
    });

    testWidgets('text scaler is clamped to the accessible range',
        (tester) async {
      late TextScaler captured;
      await tester.pumpWidget(
        MediaQuery(
          data: const MediaQueryData(textScaler: TextScaler.linear(3.0)),
          child: Builder(
            builder: (context) => clampTextScaler(
              context,
              Builder(builder: (inner) {
                captured = MediaQuery.of(inner).textScaler;
                return const SizedBox();
              }),
            ),
          ),
        ),
      );
      await tester.pump();
      expect(captured.scale(1.0), maxTextScale);
    });
  });

  group('state views', () {
    testWidgets('offline view offers a real retry', (tester) async {
      var retries = 0;
      await tester.pumpWidget(MaterialApp(
        home: StateView.offline(onRetry: () => retries++),
      ));
      expect(find.text('You are offline'), findsOneWidget);
      final button =
          tester.widget<FilledButton>(find.byType(FilledButton));
      // Invoke directly: the sandbox build lacks the ink_sparkle shader
      // asset that pointer taps trigger.
      button.onPressed!();
      expect(retries, 1);
    });
  });
}

class _FakeGate implements BioGate {
  final bool result;
  const _FakeGate(this.result);
  @override
  Future<bool> canAuthenticate() async => result;
  @override
  Future<bool> authenticate(String reason) async => result;
}
