import 'package:flutter/material.dart';

import '../api/client.dart';

/// Contributions screen: full contribution history (credits in green).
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

  @override
  void initState() {
    super.initState();
    _load();
  }

  Future<void> _load() async {
    setState(() => _error = '');
    try {
      final items = await widget.api.contributions(widget.memberId);
      if (mounted) setState(() => _items = items);
    } on OfflineException {
      if (mounted) {
        setState(() {
          _error = 'You are offline — contribution history needs a connection.';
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
        onRefresh: _load,
        child: _items == null
            ? const Center(child: CircularProgressIndicator())
            : ListView(
                physics: const AlwaysScrollableScrollPhysics(),
                padding: const EdgeInsets.all(16),
                children: [
                  if (_error.isNotEmpty)
                    Padding(
                      padding: const EdgeInsets.only(bottom: 12),
                      child:
                          Text(_error, style: const TextStyle(color: Colors.red)),
                    ),
                  if (_items!.isEmpty && _error.isEmpty)
                    const Padding(
                      padding: EdgeInsets.only(top: 40),
                      child: Center(
                          child: Text('No contributions posted yet.')),
                    ),
                  ..._items!.map((c) => Card(
                        child: ListTile(
                          leading: Icon(
                            c.amountKobo >= 0
                                ? Icons.arrow_downward
                                : Icons.arrow_upward,
                            color: c.amountKobo >= 0 ? Colors.green : Colors.red,
                          ),
                          title: Text(c.description),
                          subtitle: Text(c.date),
                          trailing: Text(
                            formatNaira(c.amountKobo),
                            style: TextStyle(
                              fontWeight: FontWeight.bold,
                              color: c.amountKobo >= 0
                                  ? Colors.green.shade700
                                  : Colors.red.shade700,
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
