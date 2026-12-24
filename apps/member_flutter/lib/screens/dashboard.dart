import 'package:flutter/material.dart';

import '../api/cache.dart';
import '../api/client.dart';

/// Dashboard: RSA balance card, fund badge with latest unit price (NAV),
/// last contribution, quick actions. The last good response is cached and
/// re-served with a staleness indicator when the device is offline.
class DashboardScreen extends StatefulWidget {
  final ApiClient api;
  final String memberId;
  final CacheStore cache;

  const DashboardScreen({
    super.key,
    required this.api,
    required this.memberId,
    required this.cache,
  });

  @override
  State<DashboardScreen> createState() => _DashboardScreenState();
}

class _DashboardScreenState extends State<DashboardScreen> {
  Balance? _balance;
  StatementPayload? _statement;
  Map<String, FundPerf> _perf = {};
  bool _loading = true;
  bool _fromCache = false;
  DateTime? _cachedAt;
  String _error = '';

  String get _cacheKey => 'dashboard.${widget.memberId}';

  @override
  void initState() {
    super.initState();
    _refresh();
  }

  Future<void> _refresh() async {
    setState(() {
      _loading = true;
      _error = '';
    });
    try {
      final bal = await widget.api.balance(widget.memberId);
      StatementPayload? stmt;
      try {
        stmt = await widget.api.statement(widget.memberId);
      } catch (_) {
        stmt = null; // statement is best-effort on the dashboard
      }
      Map<String, FundPerf> perf = {};
      try {
        perf = await widget.api.fundPerformance();
      } catch (_) {/* prices are best-effort too */}
      if (!mounted) return;
      setState(() {
        _balance = bal;
        _statement = stmt;
        _perf = perf;
        _fromCache = false;
        _cachedAt = null;
      });
      await widget.cache.write(_cacheKey, {
        'balance': {'member_id': bal.memberId, 'balance_kobo': bal.balanceKobo},
        if (stmt != null) 'statement': stmt.toJson(),
      });
    } catch (e) {
      // Offline / server down: fall back to the last good snapshot.
      final snap = await widget.cache.read(_cacheKey);
      if (!mounted) return;
      if (snap != null) {
        setState(() {
          _balance = Balance.fromJson(
              (snap.data['balance'] as Map).cast<String, dynamic>());
          final s = snap.data['statement'];
          _statement = s is Map
              ? StatementPayload.fromJson(s.cast<String, dynamic>())
              : null;
          _fromCache = true;
          _cachedAt = snap.cachedAt;
        });
      } else if (e is OfflineException) {
        setState(() =>
            _error = 'You are offline and no saved balance is available yet.');
      } else {
        setState(() => _error = 'Could not load your balance. Pull to retry.');
      }
    } finally {
      if (mounted) setState(() => _loading = false);
    }
  }

  StatementTxn? get _lastContribution {
    final txns = _statement?.transactions ?? const <StatementTxn>[];
    final credits = txns.where((t) => t.amountKobo > 0);
    return credits.isEmpty ? null : credits.last;
  }

  String get _fundCode =>
      _statement?.holdings.isNotEmpty == true
          ? _statement!.holdings.first.fundId
          : 'Fund II';

  FundPerf? get _fundPerf {
    final code = _fundCode.replaceAll('Fund ', '').trim();
    for (final e in _perf.entries) {
      if (e.key == code || e.key == 'Fund $code' || e.value.fundId == code) {
        return e.value;
      }
    }
    return null;
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Scaffold(
      appBar: AppBar(title: const Text('My Pension')),
      body: RefreshIndicator(
        onRefresh: _refresh,
        child: ListView(
          physics: const AlwaysScrollableScrollPhysics(),
          padding: const EdgeInsets.all(16),
          children: [
            if (_fromCache)
              Card(
                color: theme.colorScheme.tertiaryContainer,
                child: Padding(
                  padding: const EdgeInsets.all(12),
                  child: Text(
                    'Offline — showing saved data'
                    '${_cachedAt != null ? ' from ${_cachedAt!.toLocal().toString().substring(0, 16)}' : ''}.',
                    style: TextStyle(color: theme.colorScheme.onTertiaryContainer),
                  ),
                ),
              ),
            if (_error.isNotEmpty)
              Card(
                color: theme.colorScheme.errorContainer,
                child: Padding(
                  padding: const EdgeInsets.all(12),
                  child: Text(_error,
                      style: TextStyle(
                          color: theme.colorScheme.onErrorContainer)),
                ),
              ),
            Card(
              child: Padding(
                padding: const EdgeInsets.all(20),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Chip(label: Text(_fundCode)),
                    const SizedBox(height: 8),
                    Text('RSA balance', style: theme.textTheme.labelLarge),
                    _loading && _balance == null
                        ? const Padding(
                            padding: EdgeInsets.symmetric(vertical: 12),
                            child: CircularProgressIndicator(),
                          )
                        : Text(
                            _balance == null
                                ? '—'
                                : formatNaira(_balance!.balanceKobo),
                            style: theme.textTheme.headlineLarge,
                          ),
                    Text(widget.memberId, style: theme.textTheme.bodySmall),
                    if (_fundPerf != null) ...[
                      const SizedBox(height: 8),
                      Text(
                        'Unit price ${formatNaira(_fundPerf!.unitPriceKobo)}'
                        '${_fundPerf!.asOf.isNotEmpty ? ' · ${_fundPerf!.asOf}' : ''}',
                        style: theme.textTheme.bodySmall,
                      ),
                    ],
                    const SizedBox(height: 12),
                    OutlinedButton.icon(
                      onPressed: _loading ? null : _refresh,
                      icon: const Icon(Icons.refresh),
                      label: Text(_loading ? 'Refreshing…' : 'Refresh'),
                    ),
                  ],
                ),
              ),
            ),
            Card(
              child: ListTile(
                leading: const Icon(Icons.payments_outlined),
                title: const Text('Last contribution'),
                subtitle: _lastContribution == null
                    ? const Text('No contributions yet')
                    : Text(
                        '${formatNaira(_lastContribution!.amountKobo)}\n${_lastContribution!.date} · ${_lastContribution!.description}'),
                isThreeLine: _lastContribution != null,
              ),
            ),
            if (_statement != null)
              Card(
                child: ListTile(
                  leading: const Icon(Icons.description_outlined),
                  title: Text('Statement · ${_statement!.period}'),
                  subtitle: Text(
                      'Closing ${formatNaira(_statement!.closingKobo)}'
                      '${_statement!.verifyCode.isNotEmpty ? ' · verify ${_statement!.verifyCode}' : ''}'),
                ),
              ),
          ],
        ),
      ),
    );
  }
}
