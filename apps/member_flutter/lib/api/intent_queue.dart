import 'cache.dart';

/// Offline intent queue for the instant top-up.
///
/// POST /api/v1/contributions/instant is a money movement with no
/// idempotency key in the API contract (see api/openapi.yaml), so the app
/// never auto-retries it — a blind replay could double-charge. Instead,
/// when the transport reports [OfflineException] (the request never
/// completed), the member may *explicitly* save the intent. The queue
/// holds exactly one pending intent (a second save replaces the first —
/// the member always finishes what they last asked for); it is replayed
/// only by the member pressing the real submit button again, which sends
/// the exact same payload the backend contract defines.
class TopUpIntent {
  final String memberId;
  final int amountKobo;
  final String rail; // 'paystack' | 'opay' | 'nip' — per the API contract
  final DateTime createdAt;

  const TopUpIntent({
    required this.memberId,
    required this.amountKobo,
    required this.rail,
    required this.createdAt,
  });

  Map<String, dynamic> toJson() => {
        'member_id': memberId,
        'amount_kobo': amountKobo,
        'rail': rail,
        'created_at': createdAt.toIso8601String(),
      };

  factory TopUpIntent.fromJson(Map<String, dynamic> j) => TopUpIntent(
        memberId: '${j['member_id'] ?? ''}',
        amountKobo: (j['amount_kobo'] as num?)?.toInt() ?? 0,
        rail: '${j['rail'] ?? 'paystack'}',
        createdAt: DateTime.tryParse('${j['created_at'] ?? ''}') ??
            DateTime.fromMillisecondsSinceEpoch(0),
      );
}

/// Stores the pending top-up intent in the same [CacheStore] as the
/// dashboard snapshot, so it survives app restarts without new plumbing.
class TopUpIntentQueue {
  static const _key = 'intent.topup';

  final CacheStore store;
  TopUpIntentQueue(this.store);

  Future<TopUpIntent?> pending() async {
    final snap = await store.read(_key);
    if (snap == null || snap.data.isEmpty) return null;
    try {
      return TopUpIntent.fromJson(snap.data);
    } catch (_) {
      return null;
    }
  }

  Future<void> save(TopUpIntent intent) => store.write(_key, intent.toJson());

  Future<void> clear() => store.write(_key, const {});
}

/// Pure staleness policy used by the offline-first screens: a snapshot is
/// "stale" (worth a quiet revalidate banner, not a blocking loader) once it
/// is older than [freshnessWindow].
const Duration freshnessWindow = Duration(minutes: 15);

bool isStale(DateTime cachedAt, {DateTime? now}) =>
    (now ?? DateTime.now()).difference(cachedAt) > freshnessWindow;

/// Stale-while-revalidate policy decision: given a cached snapshot and a
/// fetch outcome, what should the UI show?
///
///   * fresh fetch succeeded          → show fetch, overwrite cache
///   * fetch failed, snapshot exists  → show snapshot with staleness banner
///   * fetch failed, no snapshot      → blocking error/offline state
enum SwrDecision { showFresh, showStale, showError }

SwrDecision decideSwr({required bool fetchSucceeded, required bool hasSnapshot}) {
  if (fetchSucceeded) return SwrDecision.showFresh;
  return hasSnapshot ? SwrDecision.showStale : SwrDecision.showError;
}
