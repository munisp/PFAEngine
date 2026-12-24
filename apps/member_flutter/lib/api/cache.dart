import 'dart:convert';

import 'package:flutter_secure_storage/flutter_secure_storage.dart';

/// Last-good-response cache for offline tolerance (dashboard, statements).
/// Each entry records the JSON payload plus when it was captured so the UI
/// can show a staleness indicator.
class CachedPayload {
  final Map<String, dynamic> data;
  final DateTime cachedAt;
  const CachedPayload({required this.data, required this.cachedAt});

  Map<String, dynamic> toJson() =>
      {'data': data, 'cached_at': cachedAt.toIso8601String()};

  factory CachedPayload.fromJson(Map<String, dynamic> j) => CachedPayload(
        data: (j['data'] as Map).cast<String, dynamic>(),
        cachedAt:
            DateTime.tryParse('${j['cached_at'] ?? ''}') ?? DateTime.fromMillisecondsSinceEpoch(0),
      );
}

abstract class CacheStore {
  Future<CachedPayload?> read(String key);
  Future<void> write(String key, Map<String, dynamic> data);
  Future<void> clear();
}

/// Secure-storage-backed cache (small JSON snapshots only — statements and
/// balances, not media).
class SecureCacheStore implements CacheStore {
  final FlutterSecureStorage storage;
  SecureCacheStore([FlutterSecureStorage? storage])
      : storage = storage ?? const FlutterSecureStorage();

  @override
  Future<CachedPayload?> read(String key) async {
    try {
      final raw = await storage.read(key: 'pfa.cache.$key');
      if (raw == null || raw.isEmpty) return null;
      return CachedPayload.fromJson(jsonDecode(raw) as Map<String, dynamic>);
    } catch (_) {
      return null;
    }
  }

  @override
  Future<void> write(String key, Map<String, dynamic> data) => storage.write(
      key: 'pfa.cache.$key',
      value: jsonEncode(CachedPayload(data: data, cachedAt: DateTime.now()).toJson()));

  @override
  Future<void> clear() => storage.deleteAll();
}

/// In-memory cache for tests.
class MemoryCacheStore implements CacheStore {
  final map = <String, CachedPayload>{};
  @override
  Future<CachedPayload?> read(String key) async => map[key];
  @override
  Future<void> write(String key, Map<String, dynamic> data) async =>
      map[key] = CachedPayload(data: data, cachedAt: DateTime.now());
  @override
  Future<void> clear() async => map.clear();
}
