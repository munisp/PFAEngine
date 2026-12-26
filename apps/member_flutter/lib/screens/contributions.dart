import 'package:flutter/material.dart';

import '../api/client.dart';
import '../theme.dart';
import '../ux/haptics.dart';
import '../ux/skeleton.dart';
import '../ux/states.dart';

/// Contributions screen: full contribution history (credits in green).
/// Pull-to-refresh, skeleton loading, and human empty/offline states.
class ContributionsScreen extends StatefulWidget {
  final ApiClient api;
  final String memberId;
  const ContributionsScreen(
      {super.key, required this.api, required this.memberId});

  @override
  State<ContributionsScreen> createState() => _ContributionsScreenState();
}

class _ContributionsScreenState extends State<ContributionsScreen> {
  List<Contribution>? _items;
  String _error = '';
  bool _offline = false;

  @override
  void initState() {
    super.initState();
    _load();
  }

  Future<void> _load() async {
    setState(() {
      _error = '';
      _offline = false;
    });
    try {
      final items = await widget.api.contributions(widget.memberId);
      if (mounted) setState(() => _items = items);
    } on OfflineException {
      if (mounted) {
        setState(() {
          _offline = true;
          _items = const [];
        });
      }
    } catch (e) {
      if (mounted) {
        setState(() {
          _error = '$e';
          _items = const [];
        });
      }
    }
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('Contributions')),
      body: RefreshIndicator(
        onRefresh: () async {
          await _load();
          Haptics.success();
        },
        child: _items == null
            ? ListView(
                physics: const AlwaysScrollableScrollPhysics(),
                padding: AppSpacing.page,
                children: const [SkeletonList(count: 4)],
              )
            : _offline
                ? ListView(
                    physics: const AlwaysScrollableScrollPhysics(),
                    children: [
                      SizedBox(
                        height: MediaQuery.of(context).size.height * 0.6,
                        child: StateView.offline(onRetry: _load),
                      ),
                    ],
                  )
                : _error.isNotEmpty
                    ? ListView(
                        physics: const AlwaysScrollableScrollPhysics(),
                        children: [
                          SizedBox(
                            height: MediaQuery.of(context).size.height * 0.6,
                            child: StateView.error(
                                body: 'We no fit load your contributions. '
                                    'No worry — your records dey safe.',
                                onRetry: _load),
                          ),
                        ],
                      )
                    : _items!.isEmpty
                        ? ListView(
                            physics: const AlwaysScrollableScrollPhysics(),
                            children: const [
                              SizedBox(
                                height: 400,
                                child: StateView.empty(
                                  title: 'No contributions yet',
                                  body: 'When your employer or you put money '
                                      'for your RSA, e go show here.',
                                ),
                              ),
                            ],
                          )
                        : ListView(
                            physics: const AlwaysScrollableScrollPhysics(),
                            padding: AppSpacing.page,
                            children: [
                              ..._items!.map((c) => Card(
                                    child: ListTile(
                                      leading: Icon(
                                        c.amountKobo >= 0
                                            ? Icons.arrow_downward
                                            : Icons.arrow_upward,
                                        color: c.amountKobo >= 0
                                            ? AppColors.ok(context)
                                            : Theme.of(context)
                                                .colorScheme
                                                .error,
                                      ),
                                      title: Text(c.description),
                                      subtitle: Text(c.date),
                                      trailing: Text(
                                        formatNaira(c.amountKobo),
                                        style: TextStyle(
                                          fontWeight: FontWeight.bold,
                                          color: c.amountKobo >= 0
                                              ? AppColors.ok(context)
                                              : Theme.of(context)
                                                  .colorScheme
                                                  .error,
                                        ),
                                      ),
                                    ),
                                  )),
                            ],
                          ),
        ),
    );
  }
}
