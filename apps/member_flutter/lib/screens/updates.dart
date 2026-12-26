import 'package:flutter/material.dart';

import '../api/client.dart';
import '../theme.dart';
import '../ux/haptics.dart';
import '../ux/skeleton.dart';
import '../ux/states.dart';

/// Updates screen: PenCom notices, industry news and education — the
/// category-filtered published feed from GET /api/v1/news, pinned first.
class UpdatesScreen extends StatefulWidget {
  final ApiClient api;
  const UpdatesScreen({super.key, required this.api});

  @override
  State<UpdatesScreen> createState() => _UpdatesScreenState();
}

class _UpdatesScreenState extends State<UpdatesScreen> {
  static const _categories = {
    '': 'All',
    'PENCOM_NOTICE': 'PenCom',
    'INDUSTRY': 'Industry',
    'PRODUCT': 'Product',
    'EDUCATION': 'Education',
  };

  String _category = '';
  List<Article>? _articles;
  String _error = '';
  final _expanded = <String>{};

  @override
  void initState() {
    super.initState();
    _load();
  }

  bool _offline = false;

  Future<void> _load() async {
    setState(() {
      _error = '';
      _offline = false;
    });
    try {
      final articles = await widget.api.newsFeed(
          category: _category.isEmpty ? null : _category);
      if (mounted) setState(() => _articles = articles);
    } on OfflineException {
      if (mounted) {
        setState(() {
          _offline = true;
          _articles = const [];
        });
      }
    } catch (e) {
      if (mounted) {
        setState(() {
          _error = '$e';
          _articles = const [];
        });
      }
    }
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('News & updates')),
      body: RefreshIndicator(
        onRefresh: () async {
          await _load();
          Haptics.success();
        },
        child: ListView(
          physics: const AlwaysScrollableScrollPhysics(),
          padding: AppSpacing.page,
          children: [
            Wrap(
              spacing: 8,
              children: [
                for (final e in _categories.entries)
                  ChoiceChip(
                    label: Text(e.value),
                    selected: _category == e.key,
                    onSelected: (_) {
                      Haptics.select();
                      setState(() {
                        _category = e.key;
                        _articles = null;
                      });
                      _load();
                    },
                  ),
              ],
            ),
            const SizedBox(height: AppSpacing.x3),
            if (_error.isNotEmpty)
              Text(_error, style: TextStyle(color: Theme.of(context).colorScheme.error)),
            if (_articles == null)
              const SkeletonList(count: 3)
            else if (_offline)
              SizedBox(
                height: 400,
                child: StateView.offline(onRetry: _load),
              )
            else if (_articles!.isEmpty && _error.isEmpty)
              const SizedBox(
                height: 400,
                child: StateView.empty(
                  title: 'Nothing published yet',
                  body: 'When PenCom or your PFA post an update, e go land '
                      'here first.',
                ),
              )
            else
              ..._articles!.map((a) {
                final open = _expanded.contains(a.id);
                return Card(
                  child: InkWell(
                    onTap: () => setState(() =>
                        open ? _expanded.remove(a.id) : _expanded.add(a.id)),
                    child: Padding(
                      padding: const EdgeInsets.all(16),
                      child: Column(
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Row(
                            children: [
                              if (a.pinned)
                                const Padding(
                                  padding: EdgeInsets.only(right: 6),
                                  child: Icon(Icons.push_pin, size: 16),
                                ),
                              Expanded(
                                child: Text(a.title,
                                    style: const TextStyle(
                                        fontWeight: FontWeight.bold)),
                              ),
                            ],
                          ),
                          const SizedBox(height: 4),
                          Text(
                            '${_categories[a.category] ?? a.category}'
                            '${a.publishedAt.isNotEmpty ? ' · ${a.publishedAt.substring(0, a.publishedAt.length < 10 ? a.publishedAt.length : 10)}' : ''}',
                            style: Theme.of(context).textTheme.bodySmall,
                          ),
                          const SizedBox(height: 8),
                          Text(
                            a.body,
                            maxLines: open ? null : 2,
                            overflow:
                                open ? TextOverflow.visible : TextOverflow.ellipsis,
                          ),
                        ],
                      ),
                    ),
                  ),
                );
              }),
          ],
        ),
      ),
    );
  }
}
