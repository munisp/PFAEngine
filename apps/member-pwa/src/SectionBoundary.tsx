// Keeps one section's crash (e.g. an unexpected response shape) from
// blanking the whole app: the navigation stays, the section shows a
// plain message with a retry, and the error is logged for the operator.
import { Component, type ReactNode } from 'react';

interface Props { name: string; title: string; body: string; retry: string; children: ReactNode }
interface State { failed: boolean }

export default class SectionBoundary extends Component<Props, State> {
  state: State = { failed: false };

  static getDerivedStateFromError(): State {
    return { failed: true };
  }

  componentDidCatch(error: unknown) {
    console.error(`[member-pwa] section "${this.props.name}" failed to render`, error);
  }

  render() {
    if (!this.state.failed) return this.props.children;
    return (
      <div className="banner" role="alert">
        <p><strong>{this.props.title}</strong></p>
        <p>{this.props.body}</p>
        <button type="button" className="secondary" onClick={() => this.setState({ failed: false })}>{this.props.retry}</button>
      </div>
    );
  }
}
