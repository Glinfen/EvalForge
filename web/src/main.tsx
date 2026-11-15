import React, { useEffect, useState, lazy, Suspense } from "react";
import { createRoot } from "react-dom/client";
import { BrowserRouter, Link, Route, Routes } from "react-router-dom";
import {
  Alert,
  Button,
  ConfigProvider,
  Form,
  Input,
  Layout,
  Modal,
  Space,
  Spin,
  Typography,
} from "antd";
import zhCN from "antd/locale/zh_CN";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { APIError, api, result, setToken } from "./api/client";
import "./style.css";
const Experiments = lazy(() => import("./pages/Experiments"));
const ExperimentDetail = lazy(() => import("./pages/ExperimentDetail"));
const AttemptDetail = lazy(() => import("./pages/AttemptDetail"));
const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      retry: (n, e) =>
        !(e instanceof APIError && [401, 404, 410, 422].includes(e.status)) &&
        n < 3,
      retryDelay: (n) => Math.min(30000, 2000 * 2 ** n),
      refetchOnWindowFocus: false,
    },
    mutations: { retry: false },
  },
});
function App() {
  const [authorized, authorize] = useState(false),
    [error, setError] = useState(""),
    [busy, setBusy] = useState(false);
  const [form] = Form.useForm();
  const logout = () => {
    setToken("");
    authorize(false);
    queryClient.clear();
  };
  useEffect(() => {
    window.addEventListener("acp:unauthorized", logout);
    return () => window.removeEventListener("acp:unauthorized", logout);
  }, []);
  async function login({ token }: { token: string }) {
    setBusy(true);
    setError("");
    setToken(token);
    try {
      await result(api.GET("/api/v2/catalog"));
      authorize(true);
      form.resetFields();
    } catch (e) {
      setToken("");
      setError(e instanceof Error ? e.message : "连接失败");
    } finally {
      setBusy(false);
    }
  }
  return (
    <Layout className="app">
      <Layout.Header className="header">
        <Link to="/experiments" className="brand">
          ◈ Agent Control Plane
        </Link>
        <Space>
          <span className="workspace-label">评测工作台</span>
          {authorized && <Button onClick={logout}>锁定工作台</Button>}
        </Space>
      </Layout.Header>
      <Layout.Content className="content">
        {authorized ? (
          <Suspense fallback={<Spin size="large" />}>
            <Routes>
              <Route path="/" element={<Experiments />} />
              <Route path="/experiments" element={<Experiments />} />
              <Route path="/experiments/:id" element={<ExperimentDetail />} />
              <Route path="/attempts/:id" element={<AttemptDetail />} />
              <Route
                path="*"
                element={
                  <Alert
                    message="页面不存在"
                    action={<Link to="/experiments">返回评测列表</Link>}
                  />
                }
              />
            </Routes>
          </Suspense>
        ) : (
          <div className="welcome">
            <Typography.Title>连接你的评测工作台</Typography.Title>
            <p>提交评测、查看运行证据，保留每一次评分。</p>
          </div>
        )}
      </Layout.Content>
      <Modal
        open={!authorized}
        title="访问工作台"
        footer={null}
        closable={false}
        maskClosable={false}
      >
        <p>访问凭据仅保留在当前页面内存，刷新后需重新输入。</p>
        {error && <Alert type="error" message={error} />}
        <Form form={form} layout="vertical" onFinish={login}>
          <Form.Item
            name="token"
            label="平台访问凭据"
            rules={[{ required: true, message: "请输入访问凭据" }]}
          >
            <Input.Password autoComplete="off" />
          </Form.Item>
          <Button htmlType="submit" type="primary" loading={busy}>
            连接
          </Button>
        </Form>
      </Modal>
    </Layout>
  );
}
createRoot(document.getElementById("root")!).render(
  <React.StrictMode>
    <ConfigProvider
      button={{ autoInsertSpace: false }}
      locale={zhCN}
      theme={{
        token: {
          colorPrimary: "#245c49",
          borderRadius: 8,
          fontFamily: "Inter, Microsoft YaHei, sans-serif",
        },
      }}
    >
      <QueryClientProvider client={queryClient}>
        <BrowserRouter>
          <App />
        </BrowserRouter>
      </QueryClientProvider>
    </ConfigProvider>
  </React.StrictMode>,
);
