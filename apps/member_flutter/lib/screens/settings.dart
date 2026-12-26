import 'package:flutter/material.dart';

import '../security/bio_gate.dart';
import '../settings.dart';
import '../ux/haptics.dart';

/// App settings: haptic feedback toggle and the biometric app lock.
/// Preferences are device-local ([AppSettings]) — they never touch the
/// member's pension data.
class SettingsScreen extends StatefulWidget {
  final AppSettings settings;
  final BioGate bioGate;

  const SettingsScreen({
    super.key,
    required this.settings,
    required this.bioGate,
  });

  @override
  State<SettingsScreen> createState() => _SettingsScreenState();
}

class _SettingsScreenState extends State<SettingsScreen> {
  bool _checkingDevice = false;

  Future<void> _toggleBiometric(bool value) async {
    if (!value) {
      await widget.settings.setBiometricLock(false);
      return;
    }
    setState(() => _checkingDevice = true);
    final can = await widget.bioGate.canAuthenticate();
    if (!mounted) return;
    setState(() => _checkingDevice = false);
    if (!shouldRequireLock(enabled: true, canAuthenticate: can)) {
      ScaffoldMessenger.of(context).showSnackBar(const SnackBar(
        content: Text(
            'This phone no get fingerprint or face unlock set up. '
            'Set am up in your phone settings first.'),
      ));
      return;
    }
    await widget.settings.setBiometricLock(true);
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('App settings')),
      body: AnimatedBuilder(
        animation: widget.settings,
        builder: (context, _) => ListView(
          children: [
            SwitchListTile(
              secondary: const Icon(Icons.vibration),
              title: const Text('Haptic feedback'),
              subtitle: const Text(
                  'Small vibrations when you make a payment or save something.'),
              value: widget.settings.hapticsEnabled,
              onChanged: (v) {
                // Immediate confirmation of the new state: on = feel it.
                if (v) Haptics.success(settingEnabled: true);
                widget.settings.setHaptics(v);
              },
            ),
            SwitchListTile(
              secondary: const Icon(Icons.fingerprint),
              title: const Text('Biometric lock'),
              subtitle: Text(_checkingDevice
                  ? 'Checking this phone…'
                  : 'Ask for your fingerprint or face each time you open the app.'),
              value: widget.settings.biometricLockEnabled,
              onChanged: _checkingDevice ? null : _toggleBiometric,
            ),
            const Divider(),
            const ListTile(
              leading: Icon(Icons.privacy_tip_outlined),
              title: Text('Privacy'),
              subtitle: Text(
                  'Your sign-in and these settings stay on this phone — we no dey upload am.'),
            ),
          ],
        ),
      ),
    );
  }
}
