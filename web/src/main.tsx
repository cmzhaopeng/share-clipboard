import React from 'react';
import ReactDOM from 'react-dom/client';
import App from './App';
import './styles.css';
import { applyAppearance, followSystemTheme, loadAppearance } from './theme';

applyAppearance(loadAppearance());
followSystemTheme(loadAppearance);

ReactDOM.createRoot(document.getElementById('root')!).render(
  <React.StrictMode>
    <App />
  </React.StrictMode>,
);
