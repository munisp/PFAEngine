import 'package:flutter/material.dart';

import '../theme.dart';

/// Skeleton loading primitives: a soft shimmer sweep over neutral blocks,
/// used in place of raw spinners so the layout is stable while data loads.
/// Honors the OS "reduce motion" setting ([MediaQuery.disableAnimations])
/// by rendering static blocks without the sweep.
class SkeletonBox extends StatefulWidget {
  final double width;
  final double height;
  final double radius;

  const SkeletonBox({
    super.key,
    this.width = double.infinity,
    this.height = 16,
    this.radius = AppRadius.sm,
  });

  @override
  State<SkeletonBox> createState() => _SkeletonBoxState();
}

class _SkeletonBoxState extends State<SkeletonBox>
    with SingleTickerProviderStateMixin {
  late final AnimationController _controller;

  @override
  void initState() {
    super.initState();
    _controller = AnimationController(
      vsync: this,
      duration: const Duration(milliseconds: 1400),
    );
    // build() starts/stops the sweep via MediaQuery so the OS reduce-motion
    // setting applies live, including toggling while the widget is visible.
  }

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final reduce = MediaQuery.maybeOf(context)?.disableAnimations ?? false;
    if (reduce && _controller.isAnimating) _controller.stop();
    if (!reduce && !_controller.isAnimating) _controller.repeat();

    final base = Theme.of(context).colorScheme.surfaceContainerHighest;
    final highlight = Theme.of(context).colorScheme.surface;

    return Semantics(
      label: 'Loading',
      child: ClipRRect(
        borderRadius: BorderRadius.circular(widget.radius),
        child: AnimatedBuilder(
          animation: _controller,
          builder: (context, child) {
            final t = _controller.value;
            return Container(
              width: widget.width,
              height: widget.height,
              decoration: BoxDecoration(
                gradient: LinearGradient(
                  begin: Alignment(-1.0 + 2.5 * t, 0),
                  end: Alignment(-0.5 + 2.5 * t, 0),
                  colors: [base, highlight, base],
                ),
              ),
            );
          },
        ),
      ),
    );
  }
}

/// Card-shaped skeleton placeholder matching the standard card layout.
class SkeletonCard extends StatelessWidget {
  final double height;
  const SkeletonCard({super.key, this.height = 96});

  @override
  Widget build(BuildContext context) {
    return Card(
      child: Padding(
        padding: const EdgeInsets.all(AppSpacing.x4),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          mainAxisSize: MainAxisSize.min,
          children: [
            const SkeletonBox(width: 96, height: 14),
            const SizedBox(height: AppSpacing.x3),
            SkeletonBox(width: double.infinity, height: height / 3),
            const SizedBox(height: AppSpacing.x2),
            const SkeletonBox(width: 140, height: 12),
          ],
        ),
      ),
    );
  }
}

/// A column of skeleton cards for list screens.
class SkeletonList extends StatelessWidget {
  final int count;
  const SkeletonList({super.key, this.count = 3});

  @override
  Widget build(BuildContext context) {
    return Column(
      children: [
        for (var i = 0; i < count; i++)
          SkeletonCard(height: i == 0 ? 120 : 72),
      ],
    );
  }
}
