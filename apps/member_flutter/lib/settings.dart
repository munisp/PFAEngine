import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';

import 'ux/haptics.dart';

/// Member-facing app preferences (not server state): haptic feedback and
/// the biometric app lock. Persisted on-device; a store abstraction keeps
/// widget/unit tests free of platform channels.
class AppSettings extends ChangeNotifier {
  final SettingsStore _store;

  AppSettings(this._store);

  bool _hapticsEnabled = true;
  bool _biometricLockEnabled = false;
  bool _loaded = false;

  bool get hapticsEnabled => _hapticsEnabled;
  bool get biometricLockEnabled => _biometricLockEnabled;
  bool get loaded => _loaded;

  Future<void> load() async {
    final raw = await _store.read();
    if (raw != null) {
      _hapticsEnabled = raw['haptics'] != false; // default on
      _biometricLockEnabled = raw['biometric_lock'] == true; // default off
    }
    Haptics.enabled = _hapticsEnabled;
    _loaded = true;
    notifyListeners();
  }

  Future<void> setHaptics(bool value) async {
    _hapticsEnabled = value;
    Haptics.enabled = value;
    notifyListeners();
    await _persist();
  }

  Future<void> setBiometricLock(bool value) async {
    _biometricLockEnabled = value;
    notifyListeners();
    await _persist();
  }

  Future<void> _persist() => _store.write({
        'haptics': _hapticsEnabled,
        'biometric_lock': _biometricLockEnabled,
      });
}

abstract class SettingsStore {
  Future<Map<String, dynamic>?> read();
  Future<void> write(Map<String, dynamic> values);
}

/// Production store backed by the keychain/keystore.
class SecureSettingsStore implements SettingsStore {
  static const _key = 'pfa.settings';
  final FlutterSecureStorage storage;
  SecureSettingsStore([FlutterSecureStorage? storage])
      : storage = storage ?? const FlutterSecureStorage();

  @override
  Future<Map<String, dynamic>?> read() async {
    try {
      final raw = await storage.read(key: _key);
      if (raw == null || raw.isEmpty) return null;
      return (jsonDecode(raw) as Map).cast<String, dynamic>();
    } catch (_) {
      return null;
    }
  }

  @override
  Future<void> write(Map<String, dynamic> values) =>
      storage.write(key: _key, value: jsonEncode(values));
}

/// In-memory store for tests.
class MemorySettingsStore implements SettingsStore {
  Map<String, dynamic>? value;
  @override
  Future<Map<String, dynamic>?> read() async => value;
  @override
  Future<void> write(Map<String, dynamic> values) async => value = values;
}
