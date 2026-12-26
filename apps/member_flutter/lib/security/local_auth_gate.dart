import 'package:local_auth/local_auth.dart';

import 'bio_gate.dart';

/// Plugin-backed [BioGate] using `local_auth` (Face ID / Touch ID /
/// Android BiometricPrompt, with device-credential fallback).
///
/// This is the ONLY file in the app that imports `local_auth`. Keeping the
/// dependency behind lib/security/bio_gate.dart means the app always builds
/// against the abstract gate — swap the factory in main.dart to
/// [NoOpBioGate] and the plugin can be removed from pubspec.yaml without
/// touching any screen.
///
/// NOTE: `local_auth` was added to pubspec.yaml alongside this file; CI
/// must run `flutter pub get` before `flutter analyze` / `flutter test`.
class LocalAuthBioGate implements BioGate {
  final LocalAuthentication _auth;
  LocalAuthBioGate([LocalAuthentication? auth])
      : _auth = auth ?? LocalAuthentication();

  @override
  Future<bool> canAuthenticate() async {
    try {
      final supported = await _auth.isDeviceSupported();
      final hasBiometrics = (await _auth.getAvailableBiometrics()).isNotEmpty;
      return supported && (hasBiometrics || await _auth.canCheckBiometrics);
    } catch (_) {
      return false;
    }
  }

  @override
  Future<bool> authenticate(String reason) async {
    try {
      return await _auth.authenticate(
        localizedReason: reason,
        options: const AuthenticationOptions(
          stickyAuth: true,
          biometricOnly: false, // allow PIN/pattern fallback
        ),
      );
    } catch (_) {
      return false;
    }
  }
}
