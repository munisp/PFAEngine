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
  RetirementView? _oneview;
  FcyBalance? _fcy;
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
      // One retirement view ("All my pension money") — best-effort; the
      // card hides silently when the member has no extra legs.
      RetirementView? oneview;
      try {
        oneview = await widget.api.retirementView(widget.memberId);
      } catch (_) {
        oneview = null;
      }
      // FCY detail (source type + NFIU threshold) only for diaspora
      // members — dollars are shown as dollars, never converted.
      FcyBalance? fcy;
      if (oneview?.fcyCents != null) {
        try {
          fcy = await widget.api.fcyBalance(widget.memberId);
        } catch (_) {
          fcy = null;
        }
      }
      if (!mounted) return;
      setState(() {
        _balance = bal;
        _statement = stmt;
        _perf = perf;
        _oneview = oneview;
        _fcy = fcy;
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
            if (_oneview != null) _OneViewCard(oneview: _oneview!),
            if (_fcy != null) _FcyCard(fcy: _fcy!),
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

/// _OneViewCard: "All my pension money" — naira RSA + legacy entitlements +
/// NSITF credit + total. The USD leg is listed separately and never folded
/// into the naira total (see [_FcyCard]).
class _OneViewCard extends StatelessWidget {
  final RetirementView oneview;
  const _OneViewCard({required this.oneview});

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      child: Padding(
        padding: const EdgeInsets.all(16),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Text('All my pension money', style: theme.textTheme.titleMedium),
            const SizedBox(height: 8),
            _row(context,
                oneview.fundName.isNotEmpty ? oneview.fundName : 'RSA (naira)',
                formatNaira(oneview.rsaBalanceKobo)),
            if (oneview.fcyCents != null)
              _row(context, 'Dollar account (USD)',
                  formatUsd(oneview.fcyCents!)),
            for (final l in oneview.legacy)
              _row(context,
                  l.note.isNotEmpty ? '${l.scheme} · ${l.note}' : l.scheme,
                  formatNaira(l.entitlementKobo)),
            if (oneview.nsitfKobo > 0)
              _row(context, 'NSITF credit', formatNaira(oneview.nsitfKobo)),
            const Divider(),
            _row(context, 'Total', formatNaira(oneview.totalKobo),
                bold: true),
            if (oneview.totalNote.isNotEmpty)
              Text(oneview.totalNote, style: theme.textTheme.bodySmall),
            if (oneview.fcyCents != null)
              Text('Your dollar account dey shown in dollars — we no dey '
                  'convert am to naira.',
                  style: theme.textTheme.bodySmall),
          ],
        ),
      ),
    );
  }

  Widget _row(BuildContext context, String label, String value,
      {bool bold = false}) {
    return Padding(
      padding: const EdgeInsets.symmetric(vertical: 2),
      child: Row(
        mainAxisAlignment: MainAxisAlignment.spaceBetween,
        children: [
          Flexible(child: Text(label)),
          Text(value,
              style:
                  TextStyle(fontWeight: bold ? FontWeight.bold : FontWeight.w500)),
        ],
      ),
    );
  }
}

/// _FcyCard: the diaspora member's Fund VII USD account — balance in $,
/// source account type (NRNOA/Domiciliary) and the NFIU reporting note.
class _FcyCard extends StatelessWidget {
  final FcyBalance fcy;
  const _FcyCard({required this.fcy});

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      child: Padding(
        padding: const EdgeInsets.all(20),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Chip(label: Text('USD · ${fcy.sourceType}')),
            const SizedBox(height: 8),
            Text('My dollar account', style: theme.textTheme.labelLarge),
            Text(formatUsd(fcy.totalCents),
                style: theme.textTheme.headlineLarge),
            Text(
              'Retirement ${formatUsd(fcy.retirementCents)} · '
              'Withdrawable ${formatUsd(fcy.contingentCents)}',
              style: theme.textTheme.bodySmall,
            ),
            const SizedBox(height: 4),
            Text(
              'By law, NFIU go hear any deposit wey pass '
              '${formatUsd(fcy.nfiuThresholdCents)}.',
              style: theme.textTheme.bodySmall,
            ),
          ],
        ),
      ),
    );
  }
}
