// Keeps one section's crash (e.g. an unexpected response shape) from
// blanking the whole portal: the navigation stays, the section shows a
// plain message with a retry, and the error is logged for the operator.
import { Component, type ReactNode } from 'react';

interface Props { name: string; children: ReactNode }
interface State { failed: boolean }

export default class SectionBoundary extends Component<Props, State> {
  state: State = { failed: false };

  static getDerivedStateFromError(): State {
    return { failed: true };
  }

  componentDidCatch(error: unknown) {
    console.error(`[staff-portal] section "${this.props.name}" failed to render`, error);
  }

  render() {
    if (!this.state.failed) return this.props.children;
    return (
      <div className="notice danger" role="alert">
        <p><strong>{this.props.name} could not be shown.</strong></p>
        <p>The service sent something this page did not expect. Other sections still work. Try again, and report it to the platform operator if it keeps happening.</p>
        <button type="button" onClick={() => this.setState({ failed: false })}>Try again</button>
      </div>
    );
  }
}
