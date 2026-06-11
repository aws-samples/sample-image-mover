import { useState } from "react";
import { Route, Routes } from "react-router-dom";
import { TopAppBar } from "@/components/TopAppBar";
import { BottomNav } from "@/components/BottomNav";
import { Footer } from "@/components/Footer";
import { MisinstallBanner } from "@/components/MisinstallBanner";
import { RunsList } from "@/pages/RunsList";
import { RunDetail } from "@/pages/RunDetail";
import { Analytics } from "@/pages/Analytics";

/*
 * App — top-level shell + router.
 *
 * The Live Connection pill in the TopAppBar reflects the SSE
 * stream's connected state. Only the runs list page subscribes to
 * the stream in v1, so the App holds the boolean and exposes a
 * setter to whichever page owns the connection. Lifting it here
 * means the pill stays correct as the user navigates between pages.
 */
export default function App() {
  const [liveConnected, setLiveConnected] = useState(false);

  return (
    <>
      <TopAppBar liveConnected={liveConnected} />
      <main className="pt-20 pb-24 md:pb-12 px-4 max-w-[1440px] mx-auto space-y-4">
        <MisinstallBanner />
        <Routes>
          <Route
            path="/"
            element={<RunsList onLiveChange={setLiveConnected} />}
          />
          <Route path="/runs/:ns/:name" element={<RunDetail />} />
          <Route path="/analytics" element={<Analytics />} />
          <Route path="*" element={<NotFound />} />
        </Routes>
        <Footer />
      </main>
      <BottomNav />
    </>
  );
}

function NotFound() {
  return (
    <div className="glass-panel rounded-xl p-8 text-center">
      <span className="material-symbols-outlined text-on-surface-variant text-[48px]">
        help_outline
      </span>
      <h3 className="mt-3 font-headline-md text-headline-md">Page not found</h3>
    </div>
  );
}
