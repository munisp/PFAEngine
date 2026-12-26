import 'package:flutter/material.dart';

import '../api/client.dart';
import '../theme.dart';
import '../ux/haptics.dart';

/// TransferTrackingScreen: milestone timeline for an RSA transfer with the
/// current quarter and an ETD countdown. When the caller passes a transfer
/// id it loads immediately; otherwise the member enters the reference.
class TransferTrackingScreen extends StatefulWidget {
  final ApiClient api;
  final String? transferId;
  const TransferTrackingScreen({super.key, required this.api, this.transferId});

  @override
  State<TransferTrackingScreen> createState() => _TransferTrackingScreenState();
}

class _TransferTrackingScreenState extends State<TransferTrackingScreen> {
  final _id = TextEditingController();
  TransferTracking? _tracking;
  bool _busy = false;
  String _error = '';

  @override
  void initState() {
    super.initState();
    if (widget.transferId != null && widget.transferId!.isNotEmpty) {
      _id.text = widget.transferId!;
      _load();
    }
  }

  @override
  void dispose() {
    _id.dispose();
    super.dispose();
  }

  Future<void> _load() async {
    if (_id.text.trim().isEmpty) return;
    setState(() {
      _busy = true;
      _error = '';
    });
    try {
      final t = await widget.api.transferTracking(_id.text.trim());
      if (!mounted) return;
      Haptics.success();
      setState(() => _tracking = t);
    } catch (_) {
      if (!mounted) return;
      setState(() {
        _error = 'We no fit find that transfer — check the reference.';
        _tracking = null;
      });
    } finally {
      if (mounted) setState(() => _busy = false);
    }
  }

  int? get _daysToEtd {
    final etd = DateTime.tryParse(_tracking?.etd ?? '');
    if (etd == null) return null;
    return etd.difference(DateTime.now()).inDays;
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Scaffold(
      appBar: AppBar(title: const Text('Track my transfer')),
      body: RefreshIndicator(
        // Pull-to-refresh re-polls the timeline when one is on screen.
        onRefresh: _tracking != null ? _load : () async {},
        child: ListView(
          physics: const AlwaysScrollableScrollPhysics(),
          padding: AppSpacing.page,
          children: [
          Card(
            child: Padding(
              padding: const EdgeInsets.all(16),
              child: Column(
                children: [
                  TextField(
                    controller: _id,
                    decoration:
                        const InputDecoration(labelText: 'Transfer reference'),
                    onSubmitted: (_) => _load(),
                  ),
                  const SizedBox(height: 12),
                  FilledButton(
                    onPressed: _busy ? null : _load,
                    child: Text(_busy ? 'Checking…' : 'Track am'),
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
          if (_tracking != null) ...[
            Card(
              child: Padding(
                padding: const EdgeInsets.all(16),
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Chip(label: Text(_tracking!.status)),
                    Text('Transfer window: ${_tracking!.quarter}'),
                    if (_daysToEtd != null)
                      Text(_daysToEtd! >= 0
                          ? 'E suppose complete by ${_tracking!.etd} · '
                              '$_daysToEtd days remain'
                          : 'The expected date don pass — we go update you soon.'),
                  ],
                ),
              ),
            ),
            for (var i = 0; i < _tracking!.milestones.length; i++)
              _MilestoneTile(
                milestone: _tracking!.milestones[i],
                isLast: i == _tracking!.milestones.length - 1,
              ),
          ],
          ],
        ),
      ),
    );
  }
}

class _MilestoneTile extends StatelessWidget {
  final TransferMilestone milestone;
  final bool isLast;
  const _MilestoneTile({required this.milestone, required this.isLast});

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final color =
        milestone.done ? theme.colorScheme.primary : theme.disabledColor;
    return Row(
      crossAxisAlignment: CrossAxisAlignment.start,
      children: [
        Column(
          children: [
            Icon(
              milestone.done
                  ? Icons.check_circle
                  : Icons.radio_button_unchecked,
              color: color,
              size: 20,
            ),
            if (!isLast) Container(width: 2, height: 40, color: color),
          ],
        ),
        const SizedBox(width: 12),
        Expanded(
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Text(milestone.status,
                  style: const TextStyle(fontWeight: FontWeight.bold)),
              Text(
                milestone.done
                    ? milestone.note.isNotEmpty
                        ? '${milestone.at} · ${milestone.note}'
                        : milestone.at
                    : 'e never happen',
                style: theme.textTheme.bodySmall,
              ),
              const SizedBox(height: 12),
            ],
          ),
        ),
      ],
    );
  }
}
