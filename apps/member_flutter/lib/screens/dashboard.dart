import 'package:flutter/material.dart';

import '../api/cache.dart';
import '../api/client.dart';
import '../api/intent_queue.dart';
import '../theme.dart';
import '../ux/haptics.dart';
import '../ux/skeleton.dart';
import '../ux/states.dart';
import 'statement.dart';
import 'topup.dart';

/// Dashboard: RSA balance card (Hero anchor into the statement detail),
/// fund badge with latest unit price (NAV), last contribution, quick
/// actions. Offline-first: the last good response is cached and re-served
/// with a staleness banner; a saved top-up intent resurfaces here so the
/// member can finish it once they are back online.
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
  TopUpIntent? _pendingTopUp;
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
    final queue = TopUpIntentQueue(widget.cache);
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
      final pending = await queue.pending();
      if (!mounted) return;
      setState(() {
        _balance = bal;
        _statement = stmt;
        _perf = perf;
        _oneview = oneview;
        _fcy = fcy;
        _pendingTopUp = pending;
        _fromCache = false;
        _cachedAt = null;
      });
      await widget.cache.write(_cacheKey, {
        'balance': {'member_id': bal.memberId, 'balance_kobo': bal.balanceKobo},
        if (stmt != null) 'statement': stmt.toJson(),
      });
    } catch (e) {
      // Offline / server down: fall back to the last good snapshot
      // (stale-while-revalidate policy — see api/intent_queue.dart).
      final snap = await widget.cache.read(_cacheKey);
      final decision =
          decideSwr(fetchSucceeded: false, hasSnapshot: snap != null);
      final pending = await queue.pending();
      if (!mounted) return;
      if (decision == SwrDecision.showStale && snap != null) {
        setState(() {
          _balance = Balance.fromJson(
              (snap.data['balance'] as Map).cast<String, dynamic>());
          final s = snap.data['statement'];
          _statement = s is Map
              ? StatementPayload.fromJson(s.cast<String, dynamic>())
              : null;
          _pendingTopUp = pending;
          _fromCache = true;
          _cachedAt = snap.cachedAt;
        });
      } else if (e is OfflineException) {
        setState(() {
          _pendingTopUp = pending;
          _error = 'offline';
        });
      } else {
        setState(() => _error = 'error');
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
    return Scaffold(
      appBar: AppBar(title: const Text('My Pension')),
      body: RefreshIndicator(
        onRefresh: () async {
          await _refresh();
          Haptics.success();
        },
        child: ListView(
          physics: const AlwaysScrollableScrollPhysics(),
          padding: AppSpacing.page,
          children: [
            if (_fromCache) OfflineBanner(cachedAt: _cachedAt),
            if (_pendingTopUp != null)
              _PendingTopUpBanner(
                intent: _pendingTopUp!,
                onFinish: () async {
                  await Navigator.of(context).push(MaterialPageRoute(
                    builder: (_) => TopUpScreen(
                      api: widget.api,
                      memberId: widget.memberId,
                      cache: widget.cache,
                      presetAmountKobo: _pendingTopUp!.amountKobo,
                      presetRail: _pendingTopUp!.rail,
                    ),
                  ));
                  // Returning from top-up: refresh balance + queue state.
                  await _refresh();
                },
              ),
            if (_error.isNotEmpty && _balance == null)
              _error == 'offline'
                  ? StateView.offline(onRetry: _refresh)
                  : const StateView.error(
                      body: 'We no fit load your balance right now. '
                          'No worry — your money dey safe.'),
            if (_error.isEmpty || _balance != null) ...[
              _BalanceCard(
                fundCode: _fundCode,
                memberId: widget.memberId,
                balance: _balance,
                fundPerf: _fundPerf,
                loading: _loading && _balance == null,
                onOpenStatement: () => Navigator.of(context).push(
                  MaterialPageRoute(
                    builder: (_) => StatementScreen(
                        api: widget.api,
                        memberId: widget.memberId,
                        cache: widget.cache),
                  ),
                ),
              ),
              if (_loading && _balance == null) const SkeletonCard(height: 60),
              if (_oneview != null) _OneViewCard(oneview: _oneview!),
              if (_fcy != null) _FcyCard(fcy: _fcy!),
              if (!(_loading && _balance == null)) ...[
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
            ],
          ],
        ),
      ),
    );
  }
}

/// The hero balance card: the balance counts up/down whenever the value
/// changes (TweenAnimationBuilder), and the whole card flies into the
/// statement detail via a shared Hero tag.
class _BalanceCard extends StatelessWidget {
  final String fundCode;
  final String memberId;
  final Balance? balance;
  final FundPerf? fundPerf;
  final bool loading;
  final VoidCallback onOpenStatement;

  const _BalanceCard({
    required this.fundCode,
    required this.memberId,
    required this.balance,
    required this.fundPerf,
    required this.loading,
    required this.onOpenStatement,
  });

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Hero(
      tag: 'rsa-balance-card',
      child: Card(
        child: InkWell(
          onTap: onOpenStatement,
          borderRadius: AppRadius.card,
          child: Padding(
            padding: const EdgeInsets.all(AppSpacing.x5),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Row(
                  children: [
                    Chip(label: Text(fundCode)),
                    const Spacer(),
                    Icon(Icons.open_in_new,
                        size: 16, color: theme.colorScheme.onSurfaceVariant),
                  ],
                ),
                const SizedBox(height: AppSpacing.x2),
                Text('RSA balance', style: theme.textTheme.labelLarge),
                loading || balance == null
                    ? const Padding(
                        padding: EdgeInsets.symmetric(vertical: AppSpacing.x3),
                        child: SkeletonBox(width: 180, height: 34),
                      )
                    : Semantics(
                        label:
                            'RSA balance ${formatNaira(balance!.balanceKobo)}',
                        child: TweenAnimationBuilder<int>(
                          // Count to the new value on every refresh so a
                          // balance update feels alive, not jumpy.
                          tween: IntTween(begin: 0, end: balance!.balanceKobo),
                          duration: AppMotion.slow,
                          curve: AppMotion.standard,
                          builder: (context, value, _) => Text(
                            formatNaira(value),
                            style: theme.textTheme.headlineLarge,
                          ),
                        ),
                      ),
                Text(memberId, style: theme.textTheme.bodySmall),
                if (fundPerf != null) ...[
                  const SizedBox(height: AppSpacing.x2),
                  Text(
                    'Unit price ${formatNaira(fundPerf!.unitPriceKobo)}'
                    '${fundPerf!.asOf.isNotEmpty ? ' · ${fundPerf!.asOf}' : ''}',
                    style: theme.textTheme.bodySmall,
                  ),
                ],
              ],
            ),
          ),
        ),
      ),
    );
  }
}

/// Banner for the saved (offline) top-up intent. Replaying is always an
/// explicit member action — the queue never fires money movement on its
/// own (no idempotency key in the API contract).
class _PendingTopUpBanner extends StatelessWidget {
  final TopUpIntent intent;
  final VoidCallback onFinish;
  const _PendingTopUpBanner({required this.intent, required this.onFinish});

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      color: theme.colorScheme.tertiaryContainer,
      child: Padding(
        padding: const EdgeInsets.all(AppSpacing.x3),
        child: Row(
          children: [
            Icon(Icons.schedule,
                size: 20, color: theme.colorScheme.onTertiaryContainer),
            const SizedBox(width: AppSpacing.x2),
            Expanded(
              child: Text(
                'You get one top-up of ${formatNaira(intent.amountKobo)} '
                'wey never finish.',
                style: TextStyle(color: theme.colorScheme.onTertiaryContainer),
              ),
            ),
            TextButton(onPressed: onFinish, child: const Text('Finish am')),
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
        padding: const EdgeInsets.all(AppSpacing.x4),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Text('All my pension money', style: theme.textTheme.titleMedium),
            const SizedBox(height: AppSpacing.x2),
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
        padding: const EdgeInsets.all(AppSpacing.x5),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Chip(label: Text('USD · ${fcy.sourceType}')),
            const SizedBox(height: AppSpacing.x2),
            Text('My dollar account', style: theme.textTheme.labelLarge),
            Text(formatUsd(fcy.totalCents),
                style: theme.textTheme.headlineLarge),
            Text(
              'Retirement ${formatUsd(fcy.retirementCents)} · '
              'Withdrawable ${formatUsd(fcy.contingentCents)}',
              style: theme.textTheme.bodySmall,
            ),
            const SizedBox(height: AppSpacing.x1),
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
