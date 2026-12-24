import 'dart:convert';

import 'package:flutter_secure_storage/flutter_secure_storage.dart';

/// Authenticated member session, persisted between launches.
/// [token] is the gateway-issued bearer token when the deployment issues
/// one; the PWA-compatible flow (RSA PIN confirmed by a balance read) leaves
/// it empty and relies on tenant scoping.
class Session {
  final String memberId;
  final String name;
  final String phone;
  final String tenantId;
  final String? token;

  const Session({
    required this.memberId,
    required this.name,
    required this.phone,
    required this.tenantId,
    this.token,
  });

  Map<String, dynamic> toJson() => {
        'member_id': memberId,
        'name': name,
        'phone': phone,
        'tenant_id': tenantId,
        if (token != null) 'token': token,
      };

  factory Session.fromJson(Map<String, dynamic> j) => Session(
        memberId: '${j['member_id'] ?? ''}',
        name: '${j['name'] ?? ''}',
        phone: '${j['phone'] ?? ''}',
        tenantId: '${j['tenant_id'] ?? ''}',
        token: j['token'] as String?,
      );
}

/// Storage abstraction so tests can run without platform channels.
abstract class SessionStore {
  Future<Session?> read();
  Future<void> write(Session session);
  Future<void> clear();
}

/// Production store backed by flutter_secure_storage (keychain/keystore).
class SecureSessionStore implements SessionStore {
  static const _key = 'pfa.session';
  final FlutterSecureStorage storage;
  SecureSessionStore([FlutterSecureStorage? storage])
      : storage = storage ?? const FlutterSecureStorage();

  @override
  Future<Session?> read() async {
    try {
      final raw = await storage.read(key: _key);
      if (raw == null || raw.isEmpty) return null;
      return Session.fromJson(jsonDecode(raw) as Map<String, dynamic>);
    } catch (_) {
      return null;
    }
  }

  @override
  Future<void> write(Session session) =>
      storage.write(key: _key, value: jsonEncode(session.toJson()));

  @override
  Future<void> clear() => storage.delete(key: _key);
}

/// In-memory store for widget/unit tests.
class MemorySessionStore implements SessionStore {
  Session? value;
  @override
  Future<Session?> read() async => value;
  @override
  Future<void> write(Session session) async => value = session;
  @override
  Future<void> clear() async => value = null;
}
