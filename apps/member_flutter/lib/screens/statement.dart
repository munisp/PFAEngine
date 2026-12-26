import 'package:flutter/material.dart';
import 'package:qr_flutter/qr_flutter.dart';

import '../api/cache.dart';
import '../api/client.dart';
import '../theme.dart';
import '../ux/haptics.dart';
import '../ux/skeleton.dart';
import '../ux/states.dart';

/// Statements screen: on-demand statement per quarter with holdings,
/// transactions, and the HMAC verify code rendered as a QR (FR-501 —
/// QR-verifiable statements). Last good statement is cached for offline
/// viewing with a staleness indicator.
class StatementScreen extends StatefulWidget {
  final ApiClient api;
  final String memberId;
  final CacheStore cache;

  const StatementScreen({
    super.key,
    required this.api,
    required this.memberId,
    required this.cache,
  });

  @override
  State<StatementScreen> createState() => _StatementScreenState();
}

class _StatementScreenState extends State<StatementScreen> {
  late final List<String> _periods;
  late String _period;
  StatementPayload? _statement;
  bool _loading = true;
  bool _fromCache = false;
  DateTime? _cachedAt;
  String _error = '';
  String _verifyResult = '';

  String get _cacheKey => 'statement.${widget.memberId}';

  @override
  void initState() {
    super.initState();
    _periods = _recentQuarters(4);
    _period = _periods.first;
    _load();
  }

  /// Quarter labels like 2025Q4, most recent first.
  static List<String> _recentQuarters(int n) {
    final now = DateTime.now();
    var quarter = ((now.month - 1) ~/ 3) + 1;
    var year = now.year;
    final out = <String>[];
    for (var i = 0; i < n; i++) {
      out.add('${year}Q$quarter');
      quarter--;
      if (quarter == 0) {
        quarter = 4;
        year--;
      }
    }
    return out;
  }

  Future<void> _load() async {
    setState(() {
      _loading = true;
      _error = '';
      _verifyResult = '';
    });
    try {
      final s = await widget.api.statement(widget.memberId, period: _period);
      if (!mounted) return;
      setState(() {
        _statement = s;
        _fromCache = false;
        _cachedAt = null;
      });
      await widget.cache.write(_cacheKey, s.toJson());
    } catch (e) {
      final snap = await widget.cache.read(_cacheKey);
      if (!mounted) return;
      if (snap != null) {
        setState(() {
          _statement = StatementPayload.fromJson(snap.data);
          _fromCache = true;
          _cachedAt = snap.cachedAt;
        });
      } else {
        setState(() => _error =
            e is OfflineException ? 'You are offline.' : '$e');
      }
    } finally {
      if (mounted) setState(() => _loading = false);
    }
  }

  Future<void> _verify() async {
    final s = _statement;
    if (s == null) return;
    setState(() => _verifyResult = 'Verifying…');
    try {
      final ok = await widget.api
          .verifyStatement(s.rsaPin, s.period, s.closingKobo, s.verifyCode);
      if (ok) Haptics.success();
      if (mounted) {
        setState(() => _verifyResult =
            ok ? 'Statement verified ✓' : 'Verification failed');
      }
    } catch (e) {
      if (mounted) setState(() => _verifyResult = 'Could not verify: $e');
    }
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final s = _statement;
    return Scaffold(
      appBar: AppBar(title: const Text('Statements')),
      body: ListView(
        padding: const EdgeInsets.all(16),
        children: [
          DropdownButtonFormField<String>(
            initialValue: _period,
            decoration: const InputDecoration(labelText: 'Period'),
            items: [
              for (final p in _periods)
                DropdownMenuItem(value: p, child: Text(p)),
            ],
            onChanged: (v) {
              if (v != null && v != _period) {
                _period = v;
                _load();
              }
            },
          ),
          const SizedBox(height: 12),
          if (_fromCache) OfflineBanner(cachedAt: _cachedAt),
          if (_error.isNotEmpty)
            StateView.error(
                body: 'We no fit load this statement. Check your '
                    'connection, then try again.',
                onRetry: _load),
          if (_loading)
            const SkeletonList(count: 3)
          else if (s != null) ...[
            // Hero target for the dashboard balance card flight
            // (tag 'rsa-balance-card').
            Hero(
              tag: 'rsa-balance-card',
              child: Card(
                child: Padding(
                  padding: const EdgeInsets.all(AppSpacing.x4),
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Text(
                          s.memberName.isNotEmpty
                              ? s.memberName
                              : widget.memberId,
                          style: theme.textTheme.titleMedium),
                      Text('RSA ${s.rsaPin} · ${s.period}',
                          style: theme.textTheme.bodySmall),
                      const Divider(height: 24),
                      _kv('Opening balance', formatNaira(s.openingKobo)),
                      _kv('Closing balance', formatNaira(s.closingKobo)),
                    ],
                  ),
                ),
              ),
            ),
            if (s.holdings.isNotEmpty)
              Card(
                child: Column(
                  children: [
                    const ListTile(title: Text('Holdings')),
                    for (final h in s.holdings)
                      ListTile(
                        dense: true,
                        title: Text(h.fundId),
                        trailing: Text('${h.units.toStringAsFixed(4)} units'),
                      ),
                  ],
                ),
              ),
            if (s.transactions.isNotEmpty)
              Card(
                child: Column(
                  children: [
                    const ListTile(title: Text('Transactions')),
                    for (final t in s.transactions)
                      ListTile(
                        dense: true,
                        title: Text(t.description),
                        subtitle: Text(t.date),
                        trailing: Text(formatNaira(t.amountKobo)),
                      ),
                  ],
                ),
              ),
            if (s.verifyCode.isNotEmpty)
              Card(
                child: Padding(
                  padding: const EdgeInsets.all(16),
                  child: Column(
                    children: [
                      Text('Verification code', style: theme.textTheme.titleSmall),
                      const SizedBox(height: 8),
                      QrImageView(data: s.verifyCode, size: 160),
                      const SizedBox(height: 8),
                      Text(s.verifyCode, style: theme.textTheme.bodySmall),
                      TextButton(
                        onPressed: _verify,
                        child: const Text('Verify statement'),
                      ),
                      if (_verifyResult.isNotEmpty) Text(_verifyResult),
                    ],
                  ),
                ),
              ),
          ],
        ],
      ),
    );
  }

  Widget _kv(String k, String v) => Padding(
        padding: const EdgeInsets.symmetric(vertical: 2),
        child: Row(
          mainAxisAlignment: MainAxisAlignment.spaceBetween,
          children: [Text(k), Text(v, style: const TextStyle(fontWeight: FontWeight.bold))],
        ),
      );
}
