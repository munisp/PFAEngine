import 'package:flutter/material.dart';

import '../api/client.dart';

/// TopUpScreen: instant PPP (voluntary) top-up via Paystack card, OPay
/// USSD or NIP bank transfer. Quick chips keep it tappable on low-end
/// phones; the result panel shows the rail-specific instruction and the
/// reference. Amounts of ₦5,000,000+ carry the EFCC reporting note.
class TopUpScreen extends StatefulWidget {
  final ApiClient api;
  final String memberId;
  const TopUpScreen({super.key, required this.api, required this.memberId});

  @override
  State<TopUpScreen> createState() => _TopUpScreenState();
}

class _TopUpScreenState extends State<TopUpScreen> {
  static const amountChips = [1000, 5000, 10000, 50000];
  static const efccThresholdKobo = 500000000; // ₦5,000,000

  final _custom = TextEditingController();
  int _amount = 5000; // naira
  String _rail = 'paystack';
  InstantContributionResult? _result;
  bool _busy = false;
  String _error = '';

  int get _amountKobo => _amount * 100;
  bool get _efcc => _amountKobo >= efccThresholdKobo;

  Future<void> _submit() async {
    setState(() {
      _busy = true;
      _error = '';
    });
    try {
      final r = await widget.api
          .instantContribution(widget.memberId, _amountKobo, _rail);
      if (!mounted) return;
      setState(() => _result = r);
    } catch (e) {
      if (!mounted) return;
      setState(() => _error = '$e');
    } finally {
      if (mounted) setState(() => _busy = false);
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
        padding: const EdgeInsets.all(16),
        children: [
          if (_result == null) ...[
            Card(
              child: Padding(
                padding: const EdgeInsets.all(16),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Text('How much you wan add?',
                        style: theme.textTheme.labelLarge),
                    Wrap(
                      spacing: 8,
                      children: [
                        for (final a in amountChips)
                          ChoiceChip(
                            label: Text('₦${a ~/ 1000}k'),
                            selected: _amount == a && _custom.text.isEmpty,
                            onSelected: (_) {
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
                    const SizedBox(height: 12),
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
                          padding: const EdgeInsets.all(12),
                          child: Text(
                            'Contribution of ₦5,000,000 or more — EFCC go '
                            'hear am as the law talk am.',
                            style: TextStyle(
                                color: theme.colorScheme.onTertiaryContainer),
                          ),
                        ),
                      ),
                    const SizedBox(height: 8),
                    FilledButton(
                      onPressed: _busy || _amountKobo < 10000 ? null : _submit,
                      child: Text(_busy
                          ? 'Please wait…'
                          : 'Top up ${formatNaira(_amountKobo)}'),
                    ),
                    if (_error.isNotEmpty)
                      Padding(
                        padding: const EdgeInsets.only(top: 8),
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
                padding: const EdgeInsets.all(20),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Chip(label: Text(_result!.status)),
                    Text(formatNaira(_amountKobo),
                        style: theme.textTheme.headlineMedium),
                    const SizedBox(height: 12),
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
                    const SizedBox(height: 8),
                    Text('Reference: ${_result!.reference}',
                        style: theme.textTheme.bodySmall),
                    if (_result!.efccReportable || _efcc)
                      Padding(
                        padding: const EdgeInsets.only(top: 8),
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
