import 'package:flutter/material.dart';

import '../api/cache.dart';
import '../api/client.dart';
import '../api/intent_queue.dart';
import '../theme.dart';
import '../ux/haptics.dart';

/// TopUpScreen: instant PPP (voluntary) top-up via Paystack card, OPay
/// USSD or NIP bank transfer. Quick chips keep it tappable on low-end
/// phones; the result panel shows the rail-specific instruction and the
/// reference. Amounts of ₦5,000,000+ carry the EFCC reporting note.
///
/// Offline: the POST is a money movement with no idempotency key in the
/// contract, so it is never auto-retried. When the transport reports
/// [OfflineException] the member may explicitly save the intent
/// ([TopUpIntentQueue]) and finish it later from the dashboard banner.
class TopUpScreen extends StatefulWidget {
  final ApiClient api;
  final String memberId;
  final CacheStore cache;

  /// Pre-filled from a saved offline intent (dashboard banner).
  final int? presetAmountKobo;
  final String? presetRail;

  const TopUpScreen({
    super.key,
    required this.api,
    required this.memberId,
    required this.cache,
    this.presetAmountKobo,
    this.presetRail,
  });

  @override
  State<TopUpScreen> createState() => _TopUpScreenState();
}

class _TopUpScreenState extends State<TopUpScreen> {
  static const amountChips = [1000, 5000, 10000, 50000];
  static const efccThresholdKobo = 500000000; // ₦5,000,000

  late final TopUpIntentQueue _queue;
  final _custom = TextEditingController();
  late int _amount; // naira
  late String _rail;
  InstantContributionResult? _result;
  bool _busy = false;
  String _error = '';

  int get _amountKobo => _amount * 100;
  bool get _efcc => _amountKobo >= efccThresholdKobo;

  @override
  void initState() {
    super.initState();
    _queue = TopUpIntentQueue(widget.cache);
    final preset = widget.presetAmountKobo;
    _amount = preset != null ? preset ~/ 100 : 5000;
    _rail = widget.presetRail ?? 'paystack';
    if (preset != null && !amountChips.contains(_amount)) {
      _custom.text = '$_amount';
    }
  }

  Future<void> _submit() async {
    setState(() {
      _busy = true;
      _error = '';
    });
    try {
      final r = await widget.api
          .instantContribution(widget.memberId, _amountKobo, _rail);
      // A real result came back: any matching saved intent is done.
      final pending = await _queue.pending();
      if (pending != null &&
          pending.amountKobo == _amountKobo &&
          pending.rail == _rail) {
        await _queue.clear();
      }
      if (!mounted) return;
      Haptics.success();
      setState(() => _result = r);
    } on OfflineException {
      if (!mounted) return;
      setState(() => _busy = false);
      await _offerOfflineSave();
      return;
    } catch (e) {
      if (!mounted) return;
      setState(() => _error = '$e');
    }
    if (mounted) setState(() => _busy = false);
  }

  /// The request never completed (transport failed), so saving the intent
  /// is safe. Replaying is always the member pressing the real button —
  /// the queue never fires money movement on its own.
  Future<void> _offerOfflineSave() async {
    final save = await showDialog<bool>(
      context: context,
      builder: (context) => AlertDialog(
        icon: const Icon(Icons.wifi_off_outlined),
        title: const Text('You are offline'),
        content: Text(
            'We no fit reach the server, so nothing don move from your '
            'account. Make we save this top-up of '
            '${formatNaira(_amountKobo)}? You go see am for Home page '
            'when network come back.'),
        actions: [
          TextButton(
            onPressed: () => Navigator.of(context).pop(false),
            child: const Text('No, thanks'),
          ),
          FilledButton(
            onPressed: () => Navigator.of(context).pop(true),
            child: const Text('Save for later'),
          ),
        ],
      ),
    );
    if (save == true) {
      await _queue.save(TopUpIntent(
        memberId: widget.memberId,
        amountKobo: _amountKobo,
        rail: _rail,
        createdAt: DateTime.now(),
      ));
      if (!mounted) return;
      Haptics.success();
      ScaffoldMessenger.of(context).showSnackBar(SnackBar(
        content: Text(
            'Saved. Finish am from the Home page when you dey online.'),
        behavior: SnackBarBehavior.floating,
      ));
    }
  }

  @override
  void dispose() {
    _custom.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Scaffold(
      appBar: AppBar(title: const Text('Top up my pension')),
      body: ListView(
        padding: AppSpacing.page,
        children: [
          if (_result == null) ...[
            Card(
              child: Padding(
                padding: const EdgeInsets.all(AppSpacing.x4),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Text('How much you wan add?',
                        style: theme.textTheme.labelLarge),
                    const SizedBox(height: AppSpacing.x2),
                    Wrap(
                      spacing: 8,
                      children: [
                        for (final a in amountChips)
                          ChoiceChip(
                            label: Text('₦${a ~/ 1000}k'),
                            selected: _amount == a && _custom.text.isEmpty,
                            onSelected: (_) {
                              Haptics.select();
                              setState(() {
                                _amount = a;
                                _custom.clear();
                              });
                            },
                          ),
                      ],
                    ),
                    TextField(
                      controller: _custom,
                      keyboardType: TextInputType.number,
                      decoration: const InputDecoration(
                          labelText: 'Or type amount (₦)'),
                      onChanged: (v) =>
                          setState(() => _amount = int.tryParse(v) ?? 0),
                    ),
                    const SizedBox(height: AppSpacing.x3),
                    Text('How you wan pay?', style: theme.textTheme.labelLarge),
                    RadioGroup<String>(
                      groupValue: _rail,
                      onChanged: (v) => setState(() => _rail = v ?? _rail),
                      child: const Column(
                        children: [
                          RadioListTile<String>(
                            value: 'paystack',
                            title: Text('Card (Paystack)'),
                            subtitle: Text('Pay now with your debit card'),
                          ),
                          RadioListTile<String>(
                            value: 'opay',
                            title: Text('OPay'),
                            subtitle: Text('Dial the USSD code we go give you'),
                          ),
                          RadioListTile<String>(
                            value: 'nip',
                            title: Text('Bank transfer (NIP)'),
                            subtitle: Text(
                                'Transfer from your bank app with reference'),
                          ),
                        ],
                      ),
                    ),
                    if (_efcc)
                      Card(
                        color: theme.colorScheme.tertiaryContainer,
                        child: Padding(
                          padding: const EdgeInsets.all(AppSpacing.x3),
                          child: Text(
                            'Contribution of ₦5,000,000 or more — EFCC go '
                            'hear am as the law talk am.',
                            style: TextStyle(
                                color: theme.colorScheme.onTertiaryContainer),
                          ),
                        ),
                      ),
                    const SizedBox(height: AppSpacing.x2),
                    SizedBox(
                      width: double.infinity,
                      child: FilledButton(
                        onPressed:
                            _busy || _amountKobo < 10000 ? null : _submit,
                        child: Text(_busy
                            ? 'Please wait…'
                            : 'Top up ${formatNaira(_amountKobo)}'),
                      ),
                    ),
                    if (_error.isNotEmpty)
                      Padding(
                        padding: const EdgeInsets.only(top: AppSpacing.x2),
                        child: Text(_error,
                            style: TextStyle(color: theme.colorScheme.error)),
                      ),
                  ],
                ),
              ),
            ),
          ] else ...[
            Card(
              child: Padding(
                padding: const EdgeInsets.all(AppSpacing.x5),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Chip(label: Text(_result!.status)),
                    Text(formatNaira(_amountKobo),
                        style: theme.textTheme.headlineMedium),
                    const SizedBox(height: AppSpacing.x3),
                    if (_result!.authorizationUrl != null) ...[
                      const Text(
                          'Open this secure link to pay with your card:'),
                      SelectableText(_result!.authorizationUrl!,
                          style: const TextStyle(
                              decoration: TextDecoration.underline)),
                    ],
                    if (_result!.ussdCode != null) ...[
                      const Text('Dial this code on your phone to pay:'),
                      SelectableText(_result!.ussdCode!,
                          style: theme.textTheme.headlineSmall),
                    ],
                    if (_result!.nipInstruction != null) ...[
                      const Text(
                          'Transfer from your bank app with these details:'),
                      SelectableText(_result!.nipInstruction!),
                    ],
                    const SizedBox(height: AppSpacing.x2),
                    Text('Reference: ${_result!.reference}',
                        style: theme.textTheme.bodySmall),
                    if (_result!.efccReportable || _efcc)
                      Padding(
                        padding: const EdgeInsets.only(top: AppSpacing.x2),
                        child: Text(
                          'EFCC go hear this contribution as the law talk am.',
                          style: TextStyle(color: theme.colorScheme.tertiary),
                        ),
                      ),
                    TextButton(
                      onPressed: () => setState(() => _result = null),
                      child: const Text('Top up again'),
                    ),
                  ],
                ),
              ),
            ),
          ],
        ],
      ),
    );
  }
}
