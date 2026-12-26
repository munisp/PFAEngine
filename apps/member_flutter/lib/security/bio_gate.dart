import 'package:flutter/material.dart';

import '../theme.dart';

/// Biometric lock seam.
///
/// The whole app depends only on this abstraction; the default
/// [NoOpBioGate] keeps every build — with or without the `local_auth`
/// plugin — compiling and behaving as before. The plugin-backed
/// implementation lives in local_auth_gate.dart (the ONLY file importing
/// `local_auth`), so removing the dependency means touching exactly one
/// import (in main.dart).
abstract class BioGate {
  /// Whether the device can do biometric (or device-credential) auth.
  Future<bool> canAuthenticate();

  /// Prompt the member; resolves true on successful authentication.
  Future<bool> authenticate(String reason);
}

/// Default gate: no lock. Used when the member has not enabled the lock,
/// when the device lacks biometrics, and in every test environment.
class NoOpBioGate implements BioGate {
  const NoOpBioGate();
  @override
  Future<bool> canAuthenticate() async => false;
  @override
  Future<bool> authenticate(String reason) async => true;
}

/// Pure gate decision — unit-tested without a device:
/// the lock screen is required only when the member opted in AND the
/// device can actually authenticate.
bool shouldRequireLock({required bool enabled, required bool canAuthenticate}) =>
    enabled && canAuthenticate;

/// Full-screen lock shown on app resume when the member enabled the
/// biometric lock. Fails safe: if the prompt errors or is dismissed, the
/// member stays on this screen and can retry or sign out.
class BiometricLockScreen extends StatefulWidget {
  final BioGate gate;
  final VoidCallback onUnlocked;
  final VoidCallback onSignOut;

  const BiometricLockScreen({
    super.key,
    required this.gate,
    required this.onUnlocked,
    required this.onSignOut,
  });

  @override
  State<BiometricLockScreen> createState() => _BiometricLockScreenState();
}

class _BiometricLockScreenState extends State<BiometricLockScreen> {
  bool _busy = false;

  @override
  void initState() {
    super.initState();
    // Prompt immediately on show — no dead "unlock" tap required first.
    WidgetsBinding.instance.addPostFrameCallback((_) => _unlock());
  }

  Future<void> _unlock() async {
    if (_busy) return;
    setState(() => _busy = true);
    var ok = false;
    try {
      ok = await widget.gate.authenticate('Unlock your pension app');
    } catch (_) {
      ok = false;
    }
    if (!mounted) return;
    setState(() => _busy = false);
    if (ok) widget.onUnlocked();
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Scaffold(
      body: Center(
        child: Padding(
          padding: const EdgeInsets.all(AppSpacing.x6),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              Icon(Icons.lock_outline,
                  size: 56, color: theme.colorScheme.primary),
              const SizedBox(height: AppSpacing.x4),
              Text('Your pension is locked',
                  style: theme.textTheme.titleLarge),
              const SizedBox(height: AppSpacing.x2),
              Text(
                'Use your fingerprint or face to continue.',
                style: theme.textTheme.bodyMedium
                    ?.copyWith(color: theme.colorScheme.onSurfaceVariant),
                textAlign: TextAlign.center,
              ),
              const SizedBox(height: AppSpacing.x6),
              FilledButton.icon(
                onPressed: _busy ? null : _unlock,
                icon: const Icon(Icons.fingerprint),
                label: Text(_busy ? 'Checking…' : 'Unlock'),
              ),
              TextButton(
                onPressed: widget.onSignOut,
                child: const Text('Sign out instead'),
              ),
            ],
          ),
        ),
      ),
    );
  }
}
